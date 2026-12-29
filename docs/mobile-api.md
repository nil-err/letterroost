# 主客户端接口（Web 与 iOS 共用）

本文记录普通 `mailhub serve` 模式下，网页端与 [iOS 主客户端](../ios/README.md) 实际使用的接口，以及供外部脚本使用的 Scoped PAT 只读集成接口。历史 `/api/v1/` 实验协议已归档于 Git tag `archive/client-v1-experiment`。

## 约定

- 基址：站点根地址，可带路径前缀（例如 `https://mail.example.org/` 或 `https://example.org/mail/`）。下文路径均相对基址。
- 认证：除登录、移动端授权换码、健康检查外，所有接口都要求会话 Cookie `mailhub_session`。
- 会话 Cookie：`HttpOnly`、`SameSite=Lax`、`Secure`（经 HTTPS 访问时），有效期 7 天。
- 写请求（`POST` / `PUT` / `PATCH` / `DELETE`）必须带 `Origin` 头，且与站点同源，否则返回 `403`。
- 错误响应统一为 JSON：`{"error": "<说明>"}`。
- 时间字段为 RFC 3339 格式（UTC）。
- 地址列表（`to` / `cc` / `bcc`）既可以是对象数组，也可以是字符串数组：

```json
[{"name": "张三", "address": "zhangsan@example.org"}, "lisi@example.org"]
```

## 会话

### `POST /api/auth/login`

用管理员用户名和密码登录。启用了动态码验证时还要提交 `totp_code`。

| 项目 | 内容 |
| --- | --- |
| 请求体 | `{"username": "admin", "password": "...", "totp_code": "123456"}` |
| 成功 | `200`，设置会话 Cookie，返回 `{"authenticated": true, "username": "admin", "totp_enabled": true, "expires_at": "..."}` |
| 用户名或密码错误 | `401`，`{"error": "invalid username or password"}` |
| 需要动态码但未提供 | `401`，`{"error": "totp code is required", "totp_required": true}` |
| 动态码错误或已使用 | `401`，`{"error": "invalid totp code", "totp_required": true}` |
| 失败次数过多 | `429`，带 `Retry-After` 头 |

### `POST /api/auth/logout`

退出登录。除了清除浏览器 Cookie，服务端同时吊销这个会话：被复制走的旧 Cookie 立即失效，重启后依然失效。只影响当前会话，其他设备的会话不受影响。

| 项目 | 内容 |
| --- | --- |
| 请求体 | `{}` |
| 成功 | `200`，清除 Cookie，返回 `{"ok": true}` |

### `GET /api/auth/me`

查询当前会话状态。

| 项目 | 内容 |
| --- | --- |
| 成功 | `200`，`{"authenticated": true, "username": "admin", "totp_enabled": true, "expires_at": "..."}` |
| 未登录或会话失效 | `401`，`{"authenticated": false, "error": "unauthorized", "totp_required": false}` |

### `GET /api/mobile/authorize`

iOS 客户端登录的第一步，在系统网页中打开。未登录时返回网页登录页，登录后自动回到本接口。

| 项目 | 内容 |
| --- | --- |
| 查询参数 | `state`（16–256 个字符，`A-Z a-z 0-9 . _ ~ -`）、`code_challenge`（PKCE S256，43 个字符） |
| 已登录 | `302` 跳转到 `letterroost-ios://oauth/callback?code=...&state=...` |
| 未登录 | `200`，返回网页登录页 |
| 参数不合法 | `400`，`{"error": "invalid mobile authorization"}` |
| 来源校验不通过 | `403`，`{"error": "invalid mobile request"}` |

授权码有效期 1 分钟，只能使用一次，服务重启后失效。

### `POST /api/mobile/exchange`

iOS 客户端登录的第二步，用授权码换取会话。

| 项目 | 内容 |
| --- | --- |
| 请求头 | `Content-Type: application/json`、`Origin`（站点源） |
| 请求体 | `{"code": "...", "code_verifier": "..."}` |
| 成功 | `200`，设置会话 Cookie，返回 `{"authenticated": true}` |
| 授权码无效、过期或已使用 | `400`，`{"error": "invalid or expired code"}` |
| 请求格式不合法 | `400`，`{"error": "invalid mobile exchange"}` 或 `{"error": "expected JSON body"}` |
| 来源校验不通过 | `403`，`{"error": "invalid mobile request"}` |

换得的会话与网页会话相互独立：在 iOS 上退出登录不会影响网页，反之亦然。

## 账号

### `GET /api/accounts`

列出全部已接入的邮箱账号。

| 项目 | 内容 |
| --- | --- |
| 成功 | `200`，`{"accounts": [账号对象], "oauth_providers": {"google": {...}, "microsoft": {...}}}` |

账号对象的主要字段：

| 字段 | 说明 |
| --- | --- |
| `id` | 账号 ID，其他接口用它指定账号 |
| `name`、`email` | 名称与地址 |
| `provider_type` | 供应商类型 |
| `sensitivity` | `personal` 或 `work`。工作邮箱不能通过 MCP 直接发送 |
| `identities` | 发件身份列表，每项含 `id`、`email`、`display_name`、`is_default` |
| `allow_custom_from`、`allowed_from_domains` | 是否允许自定义发件地址及允许的域名 |
| `message_count` | 本地归档的邮件数 |
| `sync_status`、`last_error` | 同步状态与最近一次错误 |
| `skipped_count` | 本次服务启动以来，连续 5 次拉取正文缺失或不完整而跳过的邮件数 |

### `POST /api/accounts/{id}/sync`

请求立即同步该账号。

| 项目 | 内容 |
| --- | --- |
| 成功 | `202`，`{"queued": true, "account_id": "..."}` |
| 账号已停用 | `409` |
| 账号不存在 | `404` |

## 邮件

### `GET /api/nav/tree`

获取导航树：各账号的收件箱、未读、已发送数量，归档目录及邮件数，按月的归档统计。

| 项目 | 内容 |
| --- | --- |
| 成功 | `200`，`{"unified": {...}, "folders": [...], "accounts": [...]}` |

`folders` 每项含 `id`、`path`、`name`、`parent_path`、`kind`（`system` / `collection` / `legacy`）、`count`。`accounts` 每项含 `id`、`name`、`email`、`inbox_count`、`unread_count`、`sent_count`、`total_count`、`months`。

### `GET /api/messages`

邮件列表与搜索。

| 参数 | 说明 |
| --- | --- |
| `account_id` | 按账号筛选 |
| `folder` | 按归档目录路径筛选 |
| `view` | `inbox`、`starred`、`sent`、`all` |
| `month` | 按月筛选，格式 `YYYY-MM` |
| `q` | 搜索词 |
| `has_attachment` | `true` 时只返回带附件的邮件 |
| `after`、`before` | 按日期筛选 |
| `limit` | 每页数量，默认 50，最大 200 |
| `offset` | 偏移量 |

| 项目 | 内容 |
| --- | --- |
| 成功 | `200`，`{"items": [...], "total": 123, "limit": 50, "offset": 0}` |

`items` 每项含 `id`、`account_id`、`from_text`、`to_text`、`subject`、`snippet`、`date_utc`、`is_read`、`is_starred`、`is_sent`、`has_attachments`、`attachment_count`、`folders`。

### `GET /api/messages/{id}`

邮件正文与附件列表。

| 项目 | 内容 |
| --- | --- |
| 成功 | `200`，`{"message": {...}}` |
| 邮件不存在 | `404` |

邮件对象放在 `message` 字段内，与列表的 `items` 不同，不能按裸对象解码：

```json
{
  "message": {
    "id": "...",
    "account_id": "...",
    "account_name": "...",
    "account_email": "...",
    "account_provider": "...",
    "account_sensitivity": "personal",
    "remote_remove_mode": "...",
    "message_id_header": "...",
    "thread_id": "...",
    "delivered_to": "...",
    "from_text": "...",
    "from": [{"name": "...", "address": "..."}],
    "to_text": "...",
    "to": [],
    "cc": [],
    "subject": "...",
    "snippet": "...",
    "text_body": "...",
    "sanitized_html": "...",
    "date_utc": "2026-12-12T08:00:00Z",
    "received_at": "2026-12-12T08:00:00Z",
    "is_sent": false,
    "is_read": true,
    "is_starred": false,
    "state": "ARCHIVED_LOCAL",
    "inbox_active": false,
    "archive_rel_path": "...",
    "raw_size": 1234,
    "attachments": [
      {"id": "...", "part_id": "...", "filename": "receipt.pdf", "content_type": "application/pdf", "size": 1234, "is_inline": false}
    ],
    "folders": [{"id": "...", "path": "...", "kind": "collection"}],
    "thread": [
      {"id": "...", "from_text": "...", "subject": "...", "snippet": "...", "date_utc": "2026-12-12T08:00:00Z", "is_sent": false, "is_read": true, "is_current": true}
    ]
  }
}
```

详情对象与列表项的字段并不完全相同，不能互相套用：

- 详情**不包含**列表项的 `has_attachments` 和 `attachment_count`。是否带附件请以 `attachments` 数组是否为空判断。
- 详情**额外包含** `account_email`、`remote_remove_mode`、`message_id_header`、`delivered_to`、`to`、`cc`、`text_body`、`sanitized_html`、`received_at`、`archive_rel_path`、`raw_size`、`attachments`、`thread`。
- `attachments` 每项含 `id`、`part_id`、`filename`、`content_type`、`size`、`is_inline`，内嵌附件另含 `content_id`。
- `thread` 每项含 `id`、`from_text`、`subject`、`snippet`、`date_utc`、`is_sent`、`is_read`、`is_current`，其中 `is_current` 标记当前这封邮件。
- `parse_warning`、`remote_removed_at`、`remote_remove_error` 仅在有值时出现。

### `GET /api/messages/{id}/raw`

下载邮件原件（`.eml`），`Content-Type: message/rfc822`。

### `GET /api/messages/{id}/attachments/{attId}`

下载附件。加 `?inline=1` 且是安全的图片类型时以 `inline` 方式返回。

### `GET /api/messages/{id}/compose-context?mode=reply`

获取回复或转发所需的上下文：发件身份、收件人、主题、引用的正文、原邮件附件等。`mode` 取 `reply`、`reply_all` 或 `forward`。

### `POST /api/messages/{id}/flags`

更新已读、星标状态。未提交的字段保持不变。

| 项目 | 内容 |
| --- | --- |
| 请求体 | `{"is_read": true, "is_starred": false}` |
| 成功 | `200`，返回更新后的 `id`、`is_read`、`is_starred` |

### `POST /api/messages/{id}/archive`

归档邮件，可同时复制到归档目录。

| 项目 | 内容 |
| --- | --- |
| 请求体 | `{"copy_to_folder_path": "Receipts", "note": ""}` |
| 成功 | `200`，返回 `id`、`state`、`inbox_active` |

## 归档目录

### `POST /api/folders`

| 项目 | 内容 |
| --- | --- |
| 请求体 | `{"path": "Receipts/2026"}` |
| 成功 | `201`，`{"folder": {...}}` |

### `PATCH /api/folders/{id}`

重命名目录。请求体 `{"path": "新路径"}`。系统目录不能重命名（`400`）。

### `DELETE /api/folders/{id}`

删除目录及其子目录。只移除目录关联，归档原件保留。系统目录不能删除（`400`）。

### `POST /api/messages/{id}/folders`

把邮件复制到归档目录。请求体 `{"folder_path": "Receipts"}`。

### `DELETE /api/messages/{id}/folders/{folderId}`

把邮件移出归档目录。

## 草稿

草稿对象含 `id`、`account_id`、`to`、`cc`、`bcc`、`subject`、`text_body`、`html_body`、`from_address`、`from_name`、`attachments`、`content_digest`、`created_at`、`updated_at`。

### `GET /api/drafts`

| 项目 | 内容 |
| --- | --- |
| 参数 | `account_id`（可选） |
| 成功 | `200`，`{"drafts": [...]}` |

### `GET /api/drafts/{id}`

| 项目 | 内容 |
| --- | --- |
| 成功 | `200`，`{"draft": {...}}` |
| 不存在 | `404` |

### `POST /api/drafts`

| 项目 | 内容 |
| --- | --- |
| 请求体 | `{"account_id": "...", "to": [...], "subject": "...", "text_body": "..."}` |
| 成功 | `201`，`{"draft": {...}}` |
| 缺少 `account_id` | `400` |
| 账号不存在 | `404` |

### `PUT /api/drafts/{id}`

更新草稿。可带 `If-Match: "<content_digest>"`：摘要不一致时返回 `409`，防止覆盖别处的修改。

### `DELETE /api/drafts/{id}`

| 项目 | 内容 |
| --- | --- |
| 成功 | `200`，`{"deleted": true, "id": "..."}` |

### `POST /api/drafts/{id}/attachments`

上传附件。**必须带 `If-Match` 头**，值为审阅过的草稿 `content_digest`（带双引号）。

| 项目 | 内容 |
| --- | --- |
| 请求 | `multipart/form-data`，字段名 `file` |
| 成功 | `201`，`{"attachment": {...}, "content_digest": "..."}` |
| 缺少 `If-Match` | `428` |
| 摘要与当前草稿不一致 | `409` |
| 附件超过大小上限 | `413` |

同一接口也接受 `application/json`，用于转发时引用原邮件的附件：`{"source_message_id": "...", "source_attachment_id": "..."}`。

每次上传或删除附件都会改变草稿的 `content_digest`。响应里的 `content_digest` 是新的摘要，后续请求必须改用它，否则会按摘要过期返回 `409`。

### `DELETE /api/drafts/{id}/attachments/{attId}`

删除草稿附件。**必须带 `If-Match` 头**，规则与上传相同。

| 项目 | 内容 |
| --- | --- |
| 成功 | `200`，`{"deleted": true, "id": "...", "content_digest": "..."}` |
| 缺少 `If-Match` | `428` |
| 摘要与当前草稿不一致 | `409` |

## 发送

### `POST /api/drafts/{id}/send`

发送已审阅的草稿。

| 项目 | 内容 |
| --- | --- |
| 请求体 | `{"idempotency_key": "...", "expected_content_digest": "..."}` |
| 成功 | `200`，`{"sent": true, "deduplicated": false, "from_address": "...", "message_id_header": "...", "message": {...}}` |
| 草稿内容与 `expected_content_digest` 不一致 | `409` |
| 同一 `idempotency_key` 正在发送 | `409` |
| 草稿不存在 | `404` |
| 收件人、发件地址等不合法 | `400` |
| SMTP 投递失败 | `502` |

`idempotency_key` 由客户端生成，同一草稿重试时沿用同一个值：服务端会返回首次的结果而不会重复发送。`expected_content_digest` 是用户确认发送时看到的草稿摘要，用于保证发送的内容与审阅的一致。

### `POST /api/send`

不经草稿直接发送。请求体在草稿字段的基础上增加 `account_id` 与 `idempotency_key`。iOS 客户端不使用此接口。

## 审批与发送流程

网页端与 iOS 客户端发送邮件的流程相同：

1. 创建或更新草稿（`POST` / `PUT /api/drafts`），记下返回的 `content_digest`。
2. 需要附件时，带 `If-Match: "<content_digest>"` 上传（`428` 表示缺头，`409` 表示草稿已被别处修改，需重新打开核对）。每次增删附件后，用响应里的新 `content_digest` 替换本地保存的值。
3. 用户在界面上确认收件人、正文与附件。
4. 调用 `POST /api/drafts/{id}/send`，提交 `idempotency_key` 与用户确认时的 `expected_content_digest`。
5. 服务端核对摘要一致后投递。摘要不一致返回 `409`，不会发送。

工作邮箱（`sensitivity` 为 `work`）不能通过 MCP 直接发送，必须在网页或 iOS 上由人工确认后发送。

## 会话失效的情形

以下情形会让已签发的会话立即失效，客户端应引导用户重新登录：

| 情形 | 影响范围 |
| --- | --- |
| 退出登录 | 仅当前会话 |
| 修改管理员密码并重启 | 全部 Web 与 iOS 会话 |
| 换绑验证器 | 全部 Web 与 iOS 会话 |
| 恢复旧数据库快照后执行 `mailhub revoke-sessions` | 快照中的全部会话 |
| 会话超过 7 天 | 该会话 |

## 连接测试、分拣回放与只读集成接口

### `POST /api/accounts/test`

使用表单凭据或已保存的 `account_id` 在 15 秒超时内实测 IMAP 登录、`SELECT INBOX` 与可选 SMTP 登录（不落库，错误自动脱敏）。

- 请求体：`{"account_id": "...", "email": "...", "provider_type": "163", "imap_host": "...", "imap_port": 993, "smtp_host": "...", "smtp_port": 465, "auth_type": "password", "password": "..."}`
- 成功：`200`，`{"ok": true, "imap": {"ok": true, "latency_ms": 120, "messages": 42}, "smtp": {"tested": true, "ok": true, "latency_ms": 95}}`

### `POST /api/rules/dry-run` 与 `POST /api/rules/{id}/dry-run`

只读试跑分拣规则，返回近 `days`（默认 30，最大 365）天内扫描总数、命中数与样例邮件列表。

### `POST /api/rules/{id}/replay`

对近 `days` 天内命中该规则的历史邮件幂等补跑文件夹复制，可选触发带 `replay: true` 与确定性幂等 `event_id` 的 `mail.collected` 推送。返回命中数 `matched_count`、处理成功数 `applied_count`、单封处理失败数 `failed_count` 和因上限未处理数 `truncated_count`。

### `POST /api/webhooks/{id}/replay-history`

向已启用的 Webhook 订阅回放近 `days` 天匹配的 Envelope v2 历史事件（带 `replay: true` 与确定性幂等 `event_id`，遵守工作邮箱隔离与脱敏策略）。每次按订阅账号扫描最多 2,000 封，新增入队最多 `limit` 条（默认 100，最大 200）。返回实际扫描数 `total_scanned` 和是否截断 `truncated`。截断时，将 `next_cursor` 作为下一次相同请求的 `cursor` 继续扫描。

`body_mode=full` 时，纯 HTML 提取的正文超过 64 KiB 索引上限，或带正文的事件超过 2 MiB 时，`message.text_body_truncated` 为 `true`。后者省略正文。需要完整正文的订阅方应按消息 ID 读取详情。

### 只读集成取证端点（仅限 Scoped PAT，拒绝 Cookie）

认证头：`Authorization: Bearer mh_pat_...`（须含 `read` Scope，校验 `account_scopes`，每次调用均写入 `mcp_audit_logs`）。

- `GET /api/integration/messages/{id}`：返回邮件元数据、完整清洗纯文本、消毒 HTML 与附件清单（含 `sha256`）。未显式授权的工作邮箱返回 `404`；显式授权的工作邮箱强制脱敏返回元数据（`body_redacted: true`，不含正文与附件文件名）。
- `GET /api/integration/messages/{id}/attachments/{attId}`：流式返回个人邮箱附件原件，附 `X-LetterRoost-SHA256`、`Content-Type`、`Content-Disposition` 与强 `ETag` / `Cache-Control: private, no-cache`（每次访问重验鉴权并在未变更时返回 `304`）。工作邮箱附件下载一律返回 `403`。
