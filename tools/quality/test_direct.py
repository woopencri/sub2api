import io
import json
import os
import sqlite3
import tempfile
import unittest
from contextlib import closing, redirect_stdout
from unittest.mock import patch

import httpx
import sub2api_quality_direct as q


class Fingerprint:
    built_at = 'mock'

    def analyze(self, outputs, strict):
        assert not strict and len(outputs) == 1
        text = outputs[0]['text']
        return {'diagnostics': [{'parsed_numbers': 311 if text else 0}], 'prediction': text,
                'decision': 'partial' if text else 'unscorable', 'used_outputs': int(bool(text)),
                'results': [{'model': x} for x in (q.MODEL, q.DOWNGRADE)]}


class Tests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        with patch.dict(os.environ, {'SUB2API_BASE_URL': 'https://gateway.example/api/v1/',
                'SUB2API_ADMIN_API_KEY': 'test-admin', 'QUALITY_DATA_DIR': tmp.name,
                'TELEGRAM_BOT_TOKEN': '123:mock', 'TELEGRAM_CHAT_ID': '-12', 'QUALITY_INTERVAL': '0'}, clear=True):
            self.cfg = q.Config()
        self.cfg.dir.mkdir()
        self.ids = [15]
        self.tg = []
        self.calls = []
        self.blocks = []
        self.protocol = 2
        self.scope = 'account'
        self.answers = []
        self.state = 'ok'
        self.mismatch = self.fail_write = False
        self.now = 1800000000

    def server(self, req):
        if req.url.host == 'api.telegram.org':
            self.assertNotIn('x-api-key', req.headers)
            self.tg.append(json.loads(req.content)['text'])
            return httpx.Response(200, json={'ok': True})
        self.assertEqual(req.url.host, 'gateway.example')
        self.assertEqual(req.headers['x-api-key'], 'test-admin')
        self.assertNotIn('authorization', req.headers)
        self.assertTrue(req.url.path.startswith('/api/v1/admin/accounts/'))
        data = {'model': q.MODEL}
        if req.method == 'GET':
            self.assertTrue(req.url.path.endswith('/quality-candidates'))
            page = int(req.url.params['page'])
            data.update(protocol=self.protocol, cooldown_scope='account', more=page == 1, items=[] if page == 1 else [
                {'id': i, 'name': '测试' + str(i)} for i in self.ids])
        else:
            aid = int(req.url.path.split('/')[-2])
            data.update(account_id=aid, account_name='测试' + str(aid))
            body = json.loads(req.content)
            self.assertEqual(body['model'], q.MODEL)
            if req.url.path.endswith('/quality-probe'):
                self.calls.append((aid, body['prompt']))
                data.update(state=self.state, text=self.answers.pop(0) if self.answers else q.MODEL)
                if self.mismatch:
                    data.update(account_id=999)
            else:
                self.assertTrue(req.url.path.endswith('/quality-cooldown'))
                self.assertEqual(body['prediction'], q.DOWNGRADE)
                self.assertEqual(body['scope'], 'account')
                self.assertEqual(body['cooldown_seconds'], self.cfg.cooldown_seconds)
                self.blocks.append(aid)
                data['scope'] = self.scope
                data.update(state='unconfirmed' if self.fail_write else 'verified', until='2099-01-01T00:00:00Z')
        return httpx.Response(200, json={'code': 0, 'data': data})

    def job(self, expected=0, preview=False):
        # Reopen the DB on every call, just like two separate Qinglong jobs.
        with closing(sqlite3.connect(self.cfg.dir / 'checks.sqlite')) as db, \
                httpx.Client(transport=httpx.MockTransport(self.server)) as client, \
                patch.object(q.time, 'time', return_value=self.now), redirect_stdout(io.StringIO()) as log:
            self.assertEqual(q.run(self.cfg, client, Fingerprint(), db, preview), expected, log.getvalue())
        if not preview:
            text = (self.cfg.dir / 'latest.json').read_text('utf8')
            self.assertNotIn('test-admin', text)
            self.assertNotIn('123:mock', text)
            return json.loads(text)

    def test_half_hour_and_expiry(self):
        self.assertEqual(self.job()['requests'], 1)
        for _ in range(11):
            self.now += 1800
            self.assertEqual(self.job()['requests'], 0)
        self.now += 1800
        self.assertEqual(self.job()['requests'], 1)
        self.assertEqual(len(self.calls), 2)

    def test_one_sample_luna(self):
        self.answers = [q.DOWNGRADE]
        self.assertEqual(self.job()['requests'], 1)
        self.assertEqual(self.blocks, [15])
        self.assertIn('测试15', self.tg[0])
        self.assertIn('24 小时', self.tg[0])
        self.assertIn('整号临时不可调度', self.tg[0])
        self.assertIn('所有模型', self.tg[0])

    def test_fractional_cooldown(self):
        with patch.dict(os.environ, {'QUALITY_COOLDOWN_HOURS': '0.5'}):
            self.cfg.cooldown_seconds = q.cooldown_seconds()
        self.assertEqual(self.cfg.cooldown_seconds, 1800)
        self.answers = [q.DOWNGRADE]
        self.assertEqual(self.job()['results'][0]['cooldown_seconds'], 1800)
        self.assertIn('30 分钟', self.tg[0])
        self.assertEqual(self.cfg.hours, 6)

    def test_invalid_duration(self):
        for value in ('-1', '0', 'NaN', 'inf', '0.001', '8761', 'bad'):
            with patch.dict(os.environ, {'QUALITY_COOLDOWN_HOURS': value}), self.assertRaises(q.CheckError):
                q.cooldown_seconds()

    def test_old_server_fails_before_probe(self):
        self.protocol = 1
        with self.assertRaisesRegex(q.CheckError, '更新'):
            self.job()
        self.assertFalse(self.calls or self.blocks or self.tg)

    def test_wrong_cooldown_scope_is_not_success(self):
        self.scope = 'model'
        self.answers = [q.DOWNGRADE]
        report = self.job(1)
        self.assertIn('整号停调未确认', self.tg[0])
        self.assertNotIn('until', report['results'][0])
        self.assertNotIn('cooldown_scope', report['results'][0])

    def test_retry(self):
        self.answers = ['', q.MODEL]
        self.assertEqual(self.job()['requests'], 2)
        self.assertEqual(self.calls[0], self.calls[1])
        self.assertEqual(self.job()['requests'], 0)

    def test_failed_retry(self):
        self.answers = [''] * 3
        self.assertEqual(self.job(1)['requests'], 3)
        self.assertEqual(self.job()['requests'], 1)
        self.assertFalse(self.blocks or self.tg)

    def test_fairness(self):
        self.cfg.budget = 1
        self.ids = [15, 21, 27]
        self.answers = ['other', q.MODEL, q.MODEL]
        self.job(1)
        self.now += 1800
        self.job()
        self.now += 1800
        self.job()
        self.assertEqual([i for i, _ in self.calls], self.ids)

    def test_read_only_preview(self):
        self.job(preview=True)
        self.assertFalse(self.calls or self.blocks or self.tg)
        self.assertEqual(self.job()['requests'], 1)

    def test_ineligible_and_targets(self):
        self.ids = [15, 17]
        self.cfg.targets = {17, 19}
        self.state = 'skipped'
        self.job()
        self.assertEqual([a for a, _ in self.calls], [17])
        self.state = 'ok'
        self.assertEqual(self.job()['requests'], 1)

    def test_account_mismatch(self):
        self.mismatch = True
        self.answers = [q.DOWNGRADE]
        self.job(1)
        self.assertFalse(self.blocks or self.tg)

    def test_write_failure(self):
        self.fail_write = True
        self.answers = [q.DOWNGRADE]
        self.job(1)
        self.assertIn('未确认', self.tg[0])

    def test_empty(self):
        self.ids = []
        self.assertEqual(self.job()['requests'], 0)


if __name__ == '__main__':
    unittest.main()
