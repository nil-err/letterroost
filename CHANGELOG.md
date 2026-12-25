# 信巢版本记录

## Unreleased

### 架构减债与数据库瘦身（Migration v11）
- 彻底移除已归档至 `archive/client-v1-experiment` tag 的历史实验性 `/api/v1/` 体系（`internal/clientapi/`、`protocol/`、`cmd/mailhub/client_*` 及 `ios/{Core,MockApp,Stub,Integration,Tests}`），仅保留主应用 `ios/App/` 与 `docs/mobile-api.md`。
- 清理零生产调用的 `app_settings` 表及 10+ 处死代码，统一离线会话吊销入口，统一 MCP `ServerVersion` 与 IMAP `ID` 版本号为编译注入版本；支持 `LETTERROOST_*` 环境变量并自动向后兼容 `MAILHUB_*`。
- 新增 **SQLite Migration v11**（平滑兼容从 v10 线上库自动升级）：
  - 将 `messages_fts` 严格重建为外置内容表（`content='messages', content_rowid='rowid'`）并同步触发器，消除重复正文存储；
  - 删除遗留空表 `client_grants`、`client_used_refresh`、`client_cursors` 与 `app_settings`；
  - `html_body` 退出热库，改为按需从不可变 `.eml` 原件流式解析并配 32 封受限内存 LRU 缓存（异常时优雅回退 `text_body`）；
  - 为 `attachments` 增加 `content_sha256` 校验和列。
- 正文 `img src="cid:..."` 安全重写为受鉴权相对附件 URL，Web 隔离沙箱与 iOS 原生阅读器均可无裂图展示内联图片。
- 高频路径性能优化：`GET /api/nav/tree` 合并为单次聚合扫描；进程内短 TTL 缓存 Web 会话纪元与撤销集（带代次防并发旧快照回写，登出/轮换立即刷新）；不可变 `.eml` 与附件响应补齐强 `ETag` 与 `Cache-Control: private, no-cache`（每次重验鉴权并支持 `304 Not Modified`）；MCP `toolSendDraft` 改为进入 SQLite 写事务前预读并校验草稿附件字节。

### 联动协议与规则增强
- Webhook 升级为向后兼容的 **Envelope v2**（`schema_version: 2`、`has_attachments`、`attachment_count`、`attachments` 含 `sha256`）；工作邮箱 `metadata_only` 严格脱敏，绝不泄露敏感附件文件名。
- 复用 Scoped PAT（`mh_pat_*`、`scope: read`、`allowed_accounts` 与 `mcp_audit_logs`）新增只读集成取证端点 `GET /api/integration/messages/{id}` 与 `GET /api/integration/messages/{id}/attachments/{attId}`（返回 `X-LetterRoost-SHA256`，严格隔离工作邮箱）。
- 新增分拣规则只读试跑（`POST /api/rules/dry-run`、`POST /api/rules/{id}/dry-run`）、近 N 天历史回补（`POST /api/rules/{id}/replay`）以及 Webhook 历史回放（`POST /api/webhooks/{id}/replay-history`，带 `replay: true` 与确定性幂等 `event_id`）。
- 新增 `POST /api/accounts/test` 实时测试 IMAP/SMTP 登录与 `SELECT INBOX`，并在 `GET /api/accounts` 暴露 OAuth 凭据就绪状态与回调地址。

### 双端 UI/UX 打磨与自托管开箱体验
- **Web**：侧边栏收拢为单一可按账号展开的「已发送」；读信页折叠技术元信息入「详情 ▾」、按钮改「排版视图 / 纯文本」；普通人类草稿隐藏「允许 AI 发送此草稿」；设置页去卡片套娃、人话化文案、补齐 163/126/iCloud/Fastmail/QQ/Gmail/Outlook/Purelymail 预设与测试连接、规则试跑与 30 天回补入口。
- **iOS（`0.2.5 (6)`）**：品牌色统一为与 Web 一致的沉稳蓝 `#1D4ED8`，统一 5 组核心术语，空时隐藏「历史归档」；新增一级「草稿箱」入口、支持「全部回复」与自定义发件别名、默认全高自适应 HTML 排版阅读（解除 `height: 480` 双重滚动截断并支持内联图）、透传服务端具体报错。
- 清理公开仓个人化示例痕迹，新增开箱即用的 `docker-compose.example.yml` 与 `.env.example`。

## v0.2.4（2026-12-25）

- 修复 IMAP `SELECT INBOX` 失败后的退避重连、结构化日志与告警，补齐 Web 与 iOS 顶部同步异常提示条。
- 备份快照支持外移热盘（`--out-dir`/`MAILHUB_BACKUP_DIR`、`--keep`/`MAILHUB_BACKUP_KEEP`），新增定时与备份后 `wal_checkpoint(TRUNCATE)` 释放 WAL 空间。
- 修复纯 HTML 邮件正文无法被 FTS5 检索的问题（SQLite Migration v10 `text_body_derived`），新增幂等维护命令 `mailhub reindex-fts`。
- 收紧 Webhook 默认私网访问策略（默认禁止私网/回环，须显式开启 `MAILHUB_WEBHOOK_ALLOW_PRIVATE=true`）并新增 `MAILHUB_TRUSTED_PROXIES`。
- 补齐 iOS 端工作邮箱外发警告与二次确认护栏、回复/转发线程头保留与智能发件人匹配。

## v0.2.3（2026-12-13）

- 修复 Gmail 漏取 `X-GM-MSGID` 后反复移出线上收件箱失败的问题。

## v0.2.2（2026-12-12）

- 修改管理员密码后重启，自动吊销此前签发的全部网页与 iOS 会话；退出登录在服务端吊销当前会话，旧 Cookie 立即失效。
- 新增 `mailhub revoke-sessions --data-dir`，用于恢复旧数据库快照后、启动服务前使快照中的全部会话失效。详见[安装指南](INSTALL.md#会话失效)。
- 新增[主客户端接口文档](docs/mobile-api.md)，记录网页与 iOS 共用的 `/api/` 接口。
- iOS 源码版本号更新为 `0.2.2 (5)`，钥匙串服务名改为从应用 Bundle Identifier 派生。**从 `0.2.1 (4)` 升级后需重新登录一次。**

## v0.2.1（2026-12-12）

- Web 和 iOS 发信依托保存在 SQLite 的草稿投递记录。SMTP 已接收而本地归档失败后，重开草稿或更换请求键会继续归档。
- 已有历史邮件的账号会拒绝变更登录主体、认证方式和邮件端点。同一主体可以轮换密码。
- IMAP 服务端先返回正文、再返回 UID 或标志时，可以正常读取原件。回退读取会核对 UID，防止归档到错误邮件。
- 草稿附件增删会验证编辑器审阅过的摘要。并发变更时请重新打开草稿核对。
- `backup-db --output` 默认保留已存在的目标文件。显式使用 `--overwrite` 才会替换普通文件。
- 接入 GitHub Actions，运行 Web 和 Go 检查，构建并验证 Linux amd64 与 arm64 镜像。

## v0.2.0（2026-12-12）

首次在 GitHub 发布服务端、Web 与 iOS 源码，提供含 Web 的 Linux amd64 与 arm64 镜像。[GitHub 发布说明](https://github.com/nil-err/letterroost/releases/tag/v0.2.0)

- 服务端和 Web 使用 LetterRoost 品牌。命令仍为 `mailhub`，保留数据文件名、环境变量、MCP 标识和 Webhook 签名头。
- Thunderbird 导入要求显式映射。新建导入账号默认离线且按工作级别处理。
- 自有服务端与 Web 采用 AGPL-3.0-only，提供对应源码下载。
