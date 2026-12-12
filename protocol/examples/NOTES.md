## Before integration / 对照服务端前

The first pass used only draft 0.2.0. Browser login and the consent submission are outside the contract. Fixtures omit bearer headers, use synthetic state and pairing values, and show different draft versions. A single page and one new message are assumed. The client requests all three grants for this synthetic scenario. It expects a completed mock send on first lookup, 401 for revoked access and 400 for invalid refresh.

首版仅据 0.2.0 草案编写。登录和同意页面的提交方式未约定，交互样例省略 Bearer，state 和配对引用为合成值，草稿版本跨例变化。本例一次申请三项权限，假定单页、增量新增一封、首次查询模拟发信已完成、撤权后访问返回 401、刷新返回 400。

## Synthetic integration / 合成联调

The Go fixture starts a fresh HTTPS server under /hub/ and injects a local message after the snapshot. The Python adapter simulates browser actions, checks documented JSON response schemas and keeps the Web cookie separate from API requests. The pilot requires a 43-character verifier encoding 32 bytes. OpenAPI accepts a wider range. The fixtures now use matching lengths. Authorization HTML precedes the documented redirect. Revocation returns an empty JSON object with 200 where the draft specifies only the status. The client ignores that body.

Go 在 /hub/ 下启动临时 HTTPS 服务，快照后本地注入一封合成邮件。Python 适配器模拟浏览器操作，按 OpenAPI 校验有定义的 JSON 响应，Web Cookie 不传给 API。实例要求 verifier 为 32 字节编码的 43 个字符，比 OpenAPI 范围窄。样例已调整长度。授权先返回 HTML，再跳转。撤权 200 附带空 JSON 对象，草案仅约定状态，客户端忽略正文。

| Check / 实测 | Result / 结果 |
| --- | --- |
| PKCE, callback, token rotation / 授权回调与刷新轮换 | 302 → 200 → 200 |
| Snapshot, change, body / 快照、增量、正文 | Snapshot → message.upsert → Increment |
| Draft creation and review / 创建及回读 | 201 → 200 |
| Missing Web confirmation / 未确认 | 403 |
| Confirm, submit, look up, read sent copy / 确认、提交、查状态、读副本 | 200 → 202 → sent → message.upsert |
| Revoke, reuse access, reuse refresh / 撤权后再访问和刷新 | 200 → 401 → 400 |

No live delivery. The pilot excludes work accounts and omits notifications. The example keeps state in memory and fails closed on unexpected responses. It does not exercise multiple pages, durable recovery, delayed or unknown delivery, confirmation expiry, QR pairing, real browser UI, APNs or upstream mail providers. The 60-second window comes from source inspection.

未真实发信。实例排除工作邮箱，未声明通知能力。示例仅用内存，异常即停止。未测多页、持久化恢复、延迟或未知发送结果、确认超时、扫码、真实浏览器界面、APNs 和上游邮箱。60 秒时限来自静态核对。

## Personal sign-in / 个人模式首次登录

The independent personal example starts with only the chosen service and requests mail.read. Its test adapter submits a temporary service login on the authorization page, checks the 303 continuation, approves the original request and hands the 302 callback to the client. The client uses PKCE and a bearer token to obtain exactly one self identity. Anonymous, cookie-only and revoked account access must return 401. The harness exercises the server handlers over TLS. It substitutes the provider binding check and does not run an Apple browser session or deliver mail.

个人示例只从所选服务开始，申请 mail.read。测试适配器在授权页提交临时登录信息，校验 303 继续原请求，同意后把 302 回调交给客户端。客户端用 PKCE 换码，凭 Bearer 令牌取得唯一 self 身份。匿名、仅带 Cookie 和撤权后的账号访问均须返回 401。回环通过 TLS 调用服务端处理逻辑，替代上游绑定核验，不运行苹果浏览器会话，不投递邮件。
