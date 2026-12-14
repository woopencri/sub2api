# Sub2API 定向单题检测

此 fork 在上游管理接口中加入按账号 ID 发题、筛选正常账号和整号临时停调的功能。青龙脚本仅需全权管理员密钥，直接通过账号本身的认证和代理发送探测。首次使用请停用旧的随机抽检任务。

本版使用定向检测协议 v2。升级时先暂停旧任务，更新镜像和 `sub2api_quality_direct.py` 后再启用。新版脚本遇到旧接口会在发题前停止，后端拒绝未明确指定 `scope=account` 的旧停调请求。历史单模型冷却不会自动扩大到整号。

## 1. GHCR 镜像部署

`main` 分支每次推送后，GitHub Actions 的 `Quality image` 工作流运行定向测试，然后为 `linux/amd64` 和 `linux/arm64` 构建镜像。也可以在 Actions 页面手动运行。无需在 GitHub 配置青龙的密钥或通知信息。上游更新合并到本 fork 的 `main` 后同样触发。合并操作需自行执行。

部署前备份数据与现有 Compose 配置。保留原数据库、Redis、数据卷及环境变量，只改 `sub2api` 服务的 `image` 一行。

```yaml
image: ghcr.io/woopencri/sub2api:quality
```

```bash
docker compose pull sub2api
docker compose up -d --no-deps sub2api
docker compose exec sub2api /app/sub2api -version
```

版本信息应包含 `-quality`。可用标签有 `quality`、`latest`、`<上游版本>-quality`、`sha-<前12位提交号>`。建议用 `quality`，减少与上游自带 Release 工作流的 `latest` 标签冲突。回退时改用上一个可用的 `sha-…` 镜像或同版本官方镜像，重复拉取和重建命令。跨版本回退请先确认迁移兼容性。若 GHCR 包为私有，服务器需先用具有 `read:packages` 权限的 GitHub 凭据登录 `ghcr.io`。

## 2. 青龙配置

将 `sub2api_quality_direct.py` 上传到青龙，使用 Python 3.10+，依赖 `lmfpd==0.2.2`，沿用原来的 SDK。管理密钥可以读写全站，建议只在受信任的任务环境中设置。青龙环境变量逐项填写，普通业务 Key 不再需要。

| 环境变量 | 用途 |
|---|---|
| `SUB2API_BASE_URL` | 必填，自己的 Sub2API 根地址，也兼容末尾 `/api/v1` 或 `/v1` |
| `SUB2API_ADMIN_API_KEY` | 必填，同一把全权管理员 API Key |
| `TELEGRAM_BOT_TOKEN`、`TELEGRAM_CHAT_ID` | 降智即时通知，含账号名、ID、结果与恢复时间。通知失败不会撤销冷却 |
| `QUALITY_COOLDOWN_HOURS` | 降智后整号停调的小时数，默认 `24`。支持小数，`0.5` 为半小时，`1.5` 为 90 分钟。范围 1 分钟至 8760 小时，四舍五入到秒。只影响后续触发的停调 |
| `QUALITY_RECHECK_HOURS` | 默认 `6`，1–8760 整数小时。只对指纹第一名为 Astra 的账号生效 |
| `QUALITY_MAX_REQUESTS` | 每轮任务最多发起多少次探测，默认 `5`，可设 1–3000，包含补测和服务器跳过的探测。建议先设 `1` 验证 |
| `QUALITY_ACCOUNT_IDS` | 可选，逗号分隔的账号 ID，只在正常候选里选这些账号 |
| `QUALITY_GROUP_ID` | 可选，只列出现有分组下的候选。默认全部分组。与账号 ID 筛选取交集 |
| `QUALITY_DATA_DIR` | 建议设为青龙持久卷内固定可写路径，例如 `/ql/data/sub2api-quality`。未设置时用脚本旁 `quality_data` |
| `QUALITY_INTERVAL`、`QUALITY_TIMEOUT` | 默认间隔 2 秒、HTTP 超时 190 秒，服务端每次探测限时 180 秒 |
| `QUALITY_REASONING_EFFORT` | 默认留空，也可按模型支持填 `high` 等 |
| `QUALITY_ALLOW_HTTP` | 仅在可信内网需明文 HTTP 时设 `1`，建议 HTTPS |

先用 `--self-test` 验证 SDK，再用 `--preview` 验证定向接口、显示正常候选中已到期的账号。两条命令都不消耗上游模型额度。预览不检查最终的实时并发和请求时限额。若出现 404，请核对镜像、站点和反向代理，不会转为随机抽样。

```bash
python3 sub2api_quality_direct.py --self-test
python3 sub2api_quality_direct.py --preview
```

青龙定时任务命令为 `task sub2api_quality_direct.py`，按实际脚本位置调整。可选每半小时一次。每半小时一轮、免测 6 小时，则 6 小时共 12 轮，120 个账号建议每轮至少 10 次并为重试留余量。未到期的账号不会发模型请求，全部免测时本轮消耗为零。默认每轮 5 次便于首次小规模运行。

## 3. 实际行为和限制

- 通过管理员接口获取 OpenAI `active`、可调度且支持该模型的账号。过滤错误、停用、过期、限流、临时不可调度、过载、该模型冷却中、映射到其他模型的账号。每次探测按 ID 重读账号并检查配额、运行时阻断、代理隔离和并发。支持 OAuth、Setup Token 以及支持 Responses 的 API Key。跳过影子账号、Agent Identity、模拟账号和仅 Chat Completions 的账号。
- 请求直接使用该账号的代理和认证，不占用业务 Key，不切号，不调用原管理员连通性测试的恢复逻辑。仍消耗上游额度和账号并发，不走普通业务网关的分组规则和用量计费链路。管理员可通过定向接口发送固定目标模型的自定义提示词，注意保护管理密钥。
- 每个账号默认只发一道数字题。SDK 单题排名为 `partial`，没有校准概率。计数为 0 时只对原题和原账号再试，最多两次，受本次请求预算限制。换号、模型不符、未完整返回或无排名都不会停调。单题可能误判，指纹仅衡量相似度。
- `gpt-6.3-astra` 第一名才记录正常。`gpt-5.6-luna` 第一名立即将该账号设为临时不可调度，所有模型暂停 `QUALITY_COOLDOWN_HOURS` 小时（默认 24）。各分组共用该账号的停调状态，其他账号不受影响。写入后回读账号截止时间并发送 Telegram 通知。保留已存在的更长整号停调和单独的模型限流。到期后自动解除本次限制，其余限制仍然生效。后台清除限流或账号连通性测试成功可能提前清除记录。
- 其他指纹、无法判断或失败只记录，后续任务按最久未测顺序再试。先选从未测过的账号，再按最近尝试时间从早到晚执行。`checks.sqlite` 持久化上次尝试和正常时间，按站点与模型隔离，任务用同目录文件锁避免重叠。更换目录或使用不同站点地址会产生独立记录。旧随机脚本的历史不自动导入。
- `latest.json` 为最近任务报告，`history.jsonl` 按账号追加，不记录密钥和答题正文。历史包含账号名称，请注意目录访问权限。任务返回 1 表示出现非预期指纹、无法判断、请求异常或处置/通知失败，查看日志和报告。空队列和暂时繁忙不视为失败。

## 4. 本地验证

在 `tools/quality` 目录安装 `lmfpd==0.2.2` 后，执行 `python3 -m unittest -v test_direct`。模拟测试不会请求真实账号、修改冷却或发送 Telegram。Go 测试命令见 `.github/workflows/quality-ghcr.yml`。
