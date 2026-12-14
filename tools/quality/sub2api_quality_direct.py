#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""青龙任务：Sub2API 定向单题检测。Python 3.10+，pip install lmfpd==0.2.2"""
from __future__ import annotations

import hashlib
import json
import os
import sqlite3
import sys
import time
from contextlib import closing
from datetime import datetime, timedelta, timezone
from pathlib import Path
from urllib.parse import urlsplit

try:
    import httpx
    import lmfpd
except ImportError:
    sys.exit('请在青龙任务使用的 Python 3.10+ 环境安装 lmfpd==0.2.2')

MODEL = 'gpt-6.3-astra'
DOWNGRADE = 'gpt-5.6-luna'
MAX_ZERO_RETRIES = 2
BEIJING = timezone(timedelta(hours=8))


class CheckError(Exception):
    """仅含可以安全显示的错误说明。"""


def integer(name, default, low, high):
    raw = os.getenv(name, '').strip() or str(default)
    if not raw.isdecimal() or len(raw) > 18 or not low <= int(raw) <= high:
        raise CheckError(f'{name} 应为 {low} 至 {high} 的整数')
    return int(raw)


def required(name):
    value = os.getenv(name, '').strip()
    if not value:
        raise CheckError(f'请配置 {name}')
    return value


def cooldown_seconds():
    raw = os.getenv('QUALITY_COOLDOWN_HOURS', '').strip() or '24'
    try:
        hours = float(raw)
    except ValueError:
        raise CheckError('QUALITY_COOLDOWN_HOURS 请填写小时数，例如 0.5 或 24') from None
    if not 1 / 60 <= hours <= 8760:
        raise CheckError('QUALITY_COOLDOWN_HOURS 超出范围，最短 1 分钟，最长 8760 小时')
    return round(hours * 3600)


def format_duration(seconds):
    if seconds % 3600 == 0:
        return f'{seconds // 3600} 小时'
    minutes, rest = divmod(seconds, 60)
    return f'{minutes} 分钟' + (f' {rest} 秒' if rest else '')


class Config:
    def __init__(self):
        base = required('SUB2API_BASE_URL').rstrip('/')
        self.url = base.removesuffix('/api/v1') if base.endswith('/api/v1') else base.removesuffix('/v1')
        u = urlsplit(self.url)
        if (not u.hostname or u.username is not None or u.query or u.fragment or
                u.scheme not in ('http', 'https') or self.url.endswith('/api')):
            raise CheckError('SUB2API_BASE_URL 请填写 Sub2API 站点根地址，不含凭证或参数')
        if u.scheme == 'http' and u.hostname not in ('localhost', '127.0.0.1', '::1'):
            if os.getenv('QUALITY_ALLOW_HTTP') != '1':
                raise CheckError('请使用 HTTPS。可信内网明文 HTTP 需明确设置 QUALITY_ALLOW_HTTP=1')
        self.admin = required('SUB2API_ADMIN_API_KEY')
        self.bot = os.getenv('TELEGRAM_BOT_TOKEN', '').strip()
        self.chat = os.getenv('TELEGRAM_CHAT_ID', '').strip()
        self.budget = integer('QUALITY_MAX_REQUESTS', 5, 1, 3000)
        self.hours = integer('QUALITY_RECHECK_HOURS', 6, 1, 8760)
        self.cooldown_seconds = cooldown_seconds()
        self.group = integer('QUALITY_GROUP_ID', 0, 0, 10**18 - 1)
        self.interval = integer('QUALITY_INTERVAL', 2, 0, 600)
        self.timeout = integer('QUALITY_TIMEOUT', 190, 5, 1200)
        self.effort = os.getenv('QUALITY_REASONING_EFFORT', '').strip()
        if self.effort not in ('', 'none', 'minimal', 'low', 'medium', 'high', 'xhigh'):
            raise CheckError('QUALITY_REASONING_EFFORT 值无效')
        self.targets = set()
        raw = os.getenv('QUALITY_ACCOUNT_IDS', '').strip().replace('，', ',')
        if raw:
            for part in raw.split(','):
                part = part.strip()
                if not part.isdecimal() or len(part) > 19 or int(part) <= 0:
                    raise CheckError('QUALITY_ACCOUNT_IDS 请填写逗号分隔的正整数')
                self.targets.add(int(part))
        root = os.getenv('QUALITY_DATA_DIR') or Path(__file__).resolve().parent / 'quality_data'
        # 同站点跨任务、跨分组及轮换管理密钥后沿用同一份记录。
        scope = hashlib.sha256(f'{self.url}|{MODEL}'.encode()).hexdigest()[:16]
        self.dir = Path(root) / ('direct-' + scope)


def get_json(client, method, url, **kwargs):
    # 不跟随重定向，不把鉴权头、异常响应体和密钥打印到青龙日志。
    with client.stream(method, url, **kwargs) as response:
        if response.status_code != 200:
            raise CheckError(f'{method} {urlsplit(url).path} 返回 HTTP {response.status_code}')
        data = bytearray()
        for chunk in response.iter_bytes():
            data.extend(chunk)
            if len(data) > 2 * 1024 * 1024:
                raise CheckError('响应超过 2 MiB，停止读取')
        try:
            obj = json.loads(data)
        except (ValueError, UnicodeError):
            raise CheckError('需要 JSON 响应，请检查补丁镜像和反向代理') from None
        if not isinstance(obj, dict):
            raise CheckError('收到非对象 JSON')
        return obj, response.headers


def clean_name(value):
    if not isinstance(value, str):
        return ''
    return ' '.join(''.join(c if c.isprintable() else ' ' for c in value).split())[:180]


def telegram(client, token, chat, message):
    # 不使用 get_json，避免出错时把包含机器人密钥的 URL 写入报告。
    if not token or not chat:
        return '缺少 TELEGRAM_BOT_TOKEN 或 TELEGRAM_CHAT_ID'
    try:
        resp = client.post(f'https://api.telegram.org/bot{token}/sendMessage', timeout=15,
                           follow_redirects=False, json={'chat_id': chat, 'text': message,
                           'link_preview_options': {'is_disabled': True}})
        if resp.status_code != 200 or resp.json().get('ok') is not True:
            return f'Telegram 未确认发送成功（HTTP {resp.status_code}）'
    except (httpx.HTTPError, ValueError, AttributeError, httpx.InvalidURL) as exc:
        return 'Telegram 发送异常 ' + type(exc).__name__
    return ''


def api(client, cfg, path, body=None, **params):
    opts = {'params': params} if body is None else {'json': body}
    obj, _ = get_json(client, 'GET' if body is None else 'POST',
                      cfg.url + '/api/v1/admin/accounts/' + path,
                      headers={'x-api-key': cfg.admin}, **opts)
    data = obj.get('data')
    if obj.get('code') != 0 or not isinstance(data, dict) or data.get('model') != MODEL:
        raise CheckError('接口不兼容，请确认已部署定向检测补丁')
    return data


def candidates(client, cfg):
    accounts = {}
    for page in range(1, 10001):
        data = api(client, cfg, 'quality-candidates', page=page, page_size=100, group=cfg.group)
        if data.get('protocol') != 2 or data.get('cooldown_scope') != 'account':
            raise CheckError('当前镜像不支持整号临时停调，请更新 Sub2API quality 镜像后再运行')
        if not isinstance(data.get('items'), list) or type(data.get('more')) is not bool:
            raise CheckError('候选列表协议不匹配')
        for item in data['items']:
            aid = item['id']
            if type(aid) is not int or aid <= 0:
                raise CheckError('账号 ID 异常')
            if not cfg.targets or aid in cfg.targets:
                accounts[aid] = clean_name(item['name']) or '未命名'
        if not data['more']:
            return accounts
    raise CheckError('候选列表分页超限')


def score(detector, challenge, text):
    result = detector.analyze([{'expected_count': challenge['expected_count'], 'text': text}], strict=False)
    count = result['diagnostics'][0]['parsed_numbers']
    status = '无法判定'
    if count and result['decision'] == 'partial' and result['used_outputs'] == 1:
        if not {MODEL, DOWNGRADE} <= {r['model'] for r in result['results']}:
            raise CheckError('指纹库不含两个目标模型')
        status = {MODEL: '正常', DOWNGRADE: '降智'}.get(result['prediction'], '其他指纹')
    return {'status': status, 'count': count, 'decision': result['decision'],
            'prediction': result['prediction'], 'top3': [r['model'] for r in result['results'][:3]]}


def handle_flag(client, cfg, row):
    aid = row['id']
    row['cooldown_seconds'] = cfg.cooldown_seconds
    try:
        result = api(client, cfg, f'{aid}/quality-cooldown',
                     {'model': MODEL, 'prediction': DOWNGRADE, 'scope': 'account',
                      'cooldown_seconds': cfg.cooldown_seconds})
        if (result.get('account_id') != aid or result.get('scope') != 'account'
                or result.get('state') not in ('verified', 'preserved')):
            raise CheckError('整号临时停调写入未确认')
        until = datetime.fromisoformat(result['until'].replace('Z', '+00:00'))
        if until.utcoffset() is None or until.timestamp() <= time.time():
            raise CheckError('冷却时间异常')
        row['until'] = until.isoformat()
        row['cooldown_scope'] = 'account'
        action = (f'已核验整号临时不可调度 {format_duration(cfg.cooldown_seconds)}（所有模型）'
                  if result['state'] == 'verified' else '保留已有更长的整号停调（所有模型）')
        action += f'\n预计恢复 {until.astimezone(BEIJING):%Y-%m-%d %H:%M:%S}（北京时间）'
    except (CheckError, httpx.HTTPError, ValueError, KeyError, AttributeError, TypeError) as exc:
        action = '整号停调未确认，请人工核查。' + (str(exc) if isinstance(exc, CheckError) else type(exc).__name__)
    text = (f'🔴 Sub2API 单题降智提醒\n账号 {row["name"]}（ID {aid}）\n请求 {MODEL}\n'
            f'指纹第一名 {DOWNGRADE}（单样本，无校准概率）\n{action}')
    row['cooldown_status'] = action
    print(text, flush=True)
    row['telegram_error'] = telegram(client, cfg.bot, cfg.chat, text)
    print(row['telegram_error'] or 'Telegram 已通知')


def detect(client, cfg, detector, row, report):
    aid = row['id']
    challenge = lmfpd.generate_challenges(1)[0]
    for attempt in range(MAX_ZERO_RETRIES + 1):
        if report['requests'] >= cfg.budget:
            print('本次请求预算已用完，未补齐的账号下次重试')
            break
        if report['requests']:
            time.sleep(cfg.interval)
        report['requests'] += 1
        print(f'[{report["requests"]}/{cfg.budget}] {row["name"]}（ID {aid}）' +
              (f' 原题补测 {attempt}' if attempt else ''), flush=True)
        result = api(client, cfg, f'{aid}/quality-probe',
                     {'model': MODEL, 'prompt': challenge['prompt'], 'effort': cfg.effort})
        if result.get('account_id') != aid:
            raise CheckError('账号 ID 不一致，停止检测')
        row['name'] = clean_name(result.get('account_name')) or row['name']
        if result.get('state') != 'ok':
            row['status'] = result.get('state', 'unknown_error')
            if row['status'] not in ('skipped', 'busy', 'credential_error', 'upstream_limited',
                                     'invalid_stream', 'upstream_error', 'lookup_error', 'service_unavailable'):
                raise CheckError('无法识别探测响应')
            break
        row['response_model'] = result.get('response_model', '')
        row.update(score(detector, challenge, result.get('text', '')))
        row['counts'].append(row['count'])
        if row['count']:
            break
        print('  此题有效数字为 0')


def run(cfg, client, detector, db, preview=False):
    db.execute('CREATE TABLE IF NOT EXISTS checks(id INTEGER PRIMARY KEY, attempted REAL, passed REAL)')
    prior = {aid: (last, passed) for aid, last, passed in db.execute('SELECT * FROM checks')}
    accounts = candidates(client, cfg)
    now = time.time()
    due = [aid for aid in accounts if now - prior.get(aid, (0, 0))[1] >= cfg.hours * 3600]
    due.sort(key=lambda aid: (prior.get(aid, (0, 0))[0], aid))
    print(f'候选 {len(accounts)}，正常免测 {len(accounts)-len(due)}，待检测 {len(due)}，免测 {cfg.hours} 小时')
    if cfg.targets - accounts.keys():
        print('指定账号不在可用列表', sorted(cfg.targets - accounts.keys()))
    print('降智后整号临时停调', format_duration(cfg.cooldown_seconds))
    if preview:
        for aid in due:
            print(f'  {accounts[aid]}（ID {aid}）')
        print('预览完成，未发送模型请求，未修改冷却')
        return 0
    if not cfg.bot or not cfg.chat:
        print('警告：Telegram 变量不完整，命中 Luna 仍会执行整号临时停调')
    report = {'time': datetime.now(timezone.utc).isoformat(), 'bank': detector.built_at,
              'model': MODEL, 'due': len(due), 'requests': 0, 'results': []}
    failed = False
    for aid in due:
        if report['requests'] >= cfg.budget:
            break
        row = {'id': aid, 'name': accounts[aid], 'counts': [], 'status': '检测异常'}
        report['results'].append(row)
        try:
            detect(client, cfg, detector, row, report)
        except httpx.TransportError as exc:
            row.update(status='请求异常', error=type(exc).__name__)
        except CheckError as exc:
            row.update(status='接口异常', error=str(exc))
        passed = time.time() if row['status'] == '正常' else 0
        with db:
            db.execute('INSERT OR REPLACE INTO checks VALUES (?,?,?)', (aid, time.time(), passed))
        print(f'  {row["status"]} {row.get("prediction", "")} 有效数字 {row["counts"]}', flush=True)
        if row['status'] == '降智':
            handle_flag(client, cfg, row)
            if not row.get('until') or row['telegram_error']:
                failed = True
        elif row['status'] not in ('正常', 'skipped', 'busy'):
            failed = True
        with (cfg.dir / 'history.jsonl').open('a', encoding='utf-8') as file:
            print(json.dumps({'time': report['time'], 'bank': detector.built_at, **row}, ensure_ascii=False), file=file)
        if row['status'] == '接口异常':
            print(row['error'])
            break
    temp = cfg.dir / 'latest.tmp'
    temp.write_text(json.dumps(report, ensure_ascii=False, indent=2), encoding='utf-8')
    temp.replace(cfg.dir / 'latest.json')
    print('探测请求', report['requests'], '本次处理', len(report['results']), '剩余', len(due)-len(report['results']))
    print('报告目录', cfg.dir)
    return int(failed)


def main():
    if sys.argv[1:] not in ([], ['--self-test'], ['--preview']):
        raise CheckError('参数仅支持 --self-test 或 --preview')
    preview = '--preview' in sys.argv
    detector = None if preview else lmfpd.load()
    if detector:
        c = lmfpd.generate_challenges(1)[0]
        check = score(detector, c, '15 138 287 49 310 77 200 99 244 ' * 45)
        if check['decision'] != 'partial' or not check['count'] or score(detector, c, '1 2')['count'] != 0:
            raise CheckError('单题 SDK 自检失败')
    if '--self-test' in sys.argv:
        print('单题评分与参考库检查通过', detector.built_at, '未调用 Sub2API')
        return 0
    cfg = Config()
    cfg.dir.mkdir(parents=True, exist_ok=True)
    with (cfg.dir / 'job.lock').open('a+b') as lock:
        try:
            if os.name == 'nt':
                import msvcrt
                lock.seek(0)
                msvcrt.locking(lock.fileno(), msvcrt.LK_NBLCK, 1)
            else:
                import fcntl
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            raise CheckError('无法锁定任务，请检查是否重复运行或数据目录不支持文件锁') from None
        with closing(sqlite3.connect(cfg.dir / 'checks.sqlite')) as db, \
                httpx.Client(timeout=cfg.timeout, follow_redirects=False, trust_env=False) as client:
            return run(cfg, client, detector, db, preview)


if __name__ == '__main__':
    try:
        sys.exit(main())
    except CheckError as exc:
        sys.exit(str(exc))
    except Exception as exc:
        sys.exit(f'运行异常 {type(exc).__name__}，请检查补丁版本、配置及数据目录')
