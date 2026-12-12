# LetterRoost Client Protocol（信巢客户端协议）· v1 提案

[English](README.md) · [OpenAPI 3.1](openapi.yaml) · [虚构交互](examples/exchanges.json)

**评审草案 0.2.0。** OpenAPI 描述公开提案，具体实例可能只支持部分能力。本文不提供真实服务或凭据。[许可说明](LICENSE)将协议正文归为 [CC BY 4.0](LICENSES/CC-BY-4.0.txt)，OpenAPI、示例、测试代码和项目自有生成代码归为 [MIT](LICENSES/MIT.txt)。

## iOS 个人模式

**首次登录。** 只填写 HTTPS 服务地址，保留路径前缀，匿名请求 `.well-known/mailhub`。按下文生成新的 state 和 S256 PKCE 参数，用系统浏览器会话（`ASWebAuthenticationSession`）打开服务声明的授权页。用户在服务网页登录并同意授权，App 内无需填写邮箱、上游邮箱密码或扫码。

1. 隔离的个人服务仅精确注册 `client_id=letterroost-ios` 和 `redirect_uri=letterroost-ios://oauth/callback`。授权和换码都使用这对原值。此例外仅限这项注册，公开草案仍要求 HTTPS 回调。
2. 每次授权绑定当前实例，只消费一次。完整比对查询串之前的地址，包括协议、主机和路径。拒绝用户信息、端口、多余斜杠、片段、重复或额外参数。必须返回原 state，且授权码与 `error=access_denied` 只能出现一项。拒绝或取消后停止。个人模式的 state、verifier 和授权码均为 32 字节编码的 43 个无填充 base64url 字符。
3. 向同一服务换码后，凭 Bearer 令牌在实例前缀下 GET `api/v1/accounts`。仅接受一个账号和一个 ID 为 `self` 的身份，校验 ID、地址，以及令牌和账号是否都具备 `mail.read`。将返回的账号 ID、身份 ID 和地址绑定到当前实例与授权。信息缺失、结果不唯一或绑定变化时停止，不从显示名猜测邮箱，不自动切换身份。

**网页交互。** 例如填写 `https://mail.example.org:8443/hub/`。[个人模式示例](examples/personal.py)使用绑定到该服务的请求与浏览器适配器，只申请 `mail.read`。无会话时浏览器在 `oauth/authorize` 收到 HTML，在原页提交服务用户名、密码和动态码，随后按 303 继续原授权请求。已有会话可直接进入确认页。同意后通过 302 返回已注册的 App 回调地址。登录字段与 Cookie 仅留在浏览器。匿名或只带 Cookie 取账号都返回 401。先凭 Bearer 令牌绑定唯一身份，再读取邮件。后续访问复核已保存的账号和地址。示例按个人服务的 Gmail 主地址格式校验。

**能力限制。** 个人模式仅开放一个已验证的个人 Gmail 账号，源邮件视图限最近 50 封，默认只读。可选的自发自收须同时满足草稿与发送能力、相应授权、`can_send` 和逐版本 Web 确认。只允许新建发给本人地址的纯文本邮件，不含抄送、密送或附件。下文公开草案描述的能力范围更广。

| 模式 | 客户端与回调 | 用途 |
| --- | --- | --- |
| 个人 | `letterroost-ios`，`letterroost-ios://oauth/callback` | 系统浏览器授权，单个已验证邮箱 |
| `--client-lab` | `lab`，IPv4 回环示例为 `https://127.0.0.1:8443/callback` | 隔离合成账号，无上游投递 |
| 通用测试夹具 | `test`，临时 HTTPS 实例根地址加 `callback` | 模拟同意和投递 |

lab 注册不能接收个人模式的 iOS 回调。

## 公开草案

### 首次接入

1. 从用户确认、以斜杠结尾的 HTTPS 实例地址开始，例如 `https://mail.example.org/hub/`。匿名 GET `.well-known/mailhub`。拼接时保留代理前缀 `/hub/`，仅接受位于此前缀内的相对路径，拒绝跨源、降级、路径穿越和 API 重定向。若 versions 不含 v1 就停止。相对实例解析 authorize、token、revoke、api，示例 API 根地址为 `https://mail.example.org/hub/api/v1/`。
2. 管理员在 Web 登记公共客户端名称和精确 HTTPS 回调地址，禁止通配符、查询串和片段。使用分配的 client_id，无需共享秘密。每次分别生成 32 字节安全随机数，用无填充 base64url 编码为 state 和 PKCE 的 code_verifier。对 verifier 的 ASCII 字节做 SHA-256，再用无填充 base64url 编码得到 code_challenge。系统浏览器 GET `oauth/authorize`，将 `response_type=code`、client_id、redirect_uri、空格分隔的 scope、state、`code_challenge_method=S256`、code_challenge 编为 URL 参数。初始可只申请 mail.read。用户选择邮箱并可缩减权限。服务端遇到未知客户端或无效回调时就地报错，不跳转。
3. 每次请求只接受一次匹配当前实例、回调地址与 state 的返回。参数重复、不匹配或同时返回 code 和 error 时拒绝。收到 `error=access_denied` 即停止。60 秒内向 `oauth/token` POST 表单，传 `grant_type=authorization_code`、code、client_id、redirect_uri、code_verifier。一次性授权码绑定客户端、回调、挑战值和授权。令牌存入系统安全存储。日志排除凭据、授权 URL、搜索词和邮件。
4. 后续路径相对 API 根地址，带 `Authorization: Bearer <access_token>`，默认 UTF-8 JSON。GET `accounts` 选获准邮箱，GET `messages?account_id=a1&limit=50` 收件，GET `messages/m1` 读正文。GET `messages?account_id=a1&q=Hello` 搜索主题、发件人和正文。多邮箱分别请求，无可读邮箱时提示重新授权。
5. 获得草稿及单独发信许可后，按示例 createDraft 向 `drafts` POST。核对最终版本与收件人，人工点发送后才向 `drafts/d1/send` POST `{}`，传新幂等键和带双引号的当前版本。按下文查询操作状态。

### 可选扫码配对

仅在声明 pairing 时扫描已登录 Web 显示的二维码。码中只有一次性不透明引用，取 128 位随机数做 base64url 编码，签发后 120 秒过期。实例单独选择。在同一浏览器授权请求上追加 pairing_ref。首个有效请求原子绑定引用、Web 会话、客户端、回调、state 和设备的 PKCE 挑战值。两端展示实例、客户端、申请邮箱与权限。比对挑战值前 10 个字符，Web 确认后才走正常回调。信息不符、取消、过期或重放均拒绝并作废引用，用新 state 和 verifier 重新开始。码中不得放令牌。无此能力时走普通浏览器流程。

### 授权生命周期与边界

访问令牌有效 900 秒（expires_in）。刷新令牌闲置 30 天或授权满 90 天即失效，以先到者为准。每台设备串行刷新，向 token 地址 POST 表单 `grant_type=refresh_token`、client_id、refresh_token，原子替换两个令牌。旧刷新令牌重用导致该授权下全部令牌失效。刷新结果不明时重新授权。退出时向 `oauth/revoke` POST 表单 client_id 和 token（最新刷新令牌）。已失效也返回 200。立即撤销该设备授权下的令牌、游标和订阅。断网也清理本地凭据，撤销未确认时提示到 Web 操作。

Web 列出设备、授权和最后访问时间，支持撤销。每次查询、事件返回、重放及写入都取设备、邮箱、操作权限与实例政策的交集。令牌 scope 为上限，另查每个邮箱的 scopes。身份、父目录、来源邮件与上传附件均须校验所属邮箱。禁止使用上游或 MCP 凭据。不得转授、管理实例、永久删除归档或移除线上副本（archive.remove_remote 仅预留）。失权时停止同步、锁定对应数据、清理正文附件及索引，显示待提交数量。离线时在本地授权到期后锁定，联网后复核。

| 权限 | 操作 |
| --- | --- |
| mail.read | 邮箱、目录、摘要、搜索、正文、增量及通知订阅 |
| mail.attachments | 配合 mail.read 下载附件及可选原件 |
| mail.modify | 设置已读、星标 |
| mail.organize | 创建或重命名目录、管理归属 |
| mail.draft | 创建、读取、编辑草稿及上传附件 |
| mail.send | 单独同意发送及查状态 |

## 快照、增量和阅读

ID 与游标均不透明。时间为 RFC 3339 UTC。列表按 received_at、id 依次降序。limit 默认 50，最多 200。支持 folder_id、unread、starred、q、after（含）、before（不含）。GET `folders?account_id=a1` 取目录树。已发送按邮箱归类，月份按实例时区计算。

- 每个邮箱从无筛选快照开始，固定起始水位。保持查询条件，传 `page=next_page` 直到 next_page 为空。仅开启 sync 时无筛选末页返回非空 sync_cursor。搜索和缓存窗口不推进全量游标。建立水位后拉取目录。无 sync 时回前台重取快照。
- GET `changes?cursor=c1`，游标绑定设备授权和邮箱。服务端同事务写入变更与事件。客户端按序应用，按 event_id 去重，忽略旧版本。message.upsert 重取详情，folder.upsert 刷新目录。message.remove 和 folder.remove 仅移除可见条目并保留对应版本的删除标记。整页应用成功后和 next_cursor 同事务提交，has_more 为真立即续拉。410 时保留未提交操作及草稿，重新建快照。
- archive_state（pending/stored/failed）、remote_state（present/removed/unknown）、目录归属和本机缓存相互独立。线上已移除仍能读已归档原件。默认缓存近 30 天正文，旧信和附件按需获取。
- 默认禁止脚本与远程资源。内嵌 content_id 走授权附件接口。文件名仅作提示，按 Content-Type 流式处理。GET `messages/m1/attachments/f1` 下载附件，具备 raw 时 GET `messages/m1/raw` 取 message/rfc822。两者均要求邮件读取和附件权限。

## 写入与发信

每次 API 写入前持久化新随机 Idempotency-Key。按设备、邮箱、操作与键判重，24 小时内同键不同目标、版本或载荷返回 409。比较解析后的字段和文件字节，忽略 multipart 边界。并发重复请求串行处理，先复核权限，再返回原结果，避免旧版本重试误报冲突。过期后先对账。修改已有对象需传 If-Match，例如 `"3"`，缺必需头返回 400。基于新版修改时换新键。

- 按对象顺序 PATCH `messages/m1/flags`，传目标布尔值。POST `folders` 建目录，PATCH `folders/b1` 改名。PUT 或 DELETE `messages/m1/folders/b1` 使用邮件版本，204 后重取邮件。目录归属不改变原件或线上副本。
- 有 drafts 时选本邮箱身份。回复优先原收件身份。source_message_id 和 mode（reply/reply_all/forward）成对传入或一起省略。PATCH 只传变动字段，冲突保留两版。向 `drafts/d1/attachments` POST multipart 的 file 字段，单文件不超过 max_attachment_bytes。使用返回的新版本。示例中创建为 1，编辑后为 2，上传后为 3。
- 有 send 时核对 can_send、全部收件人及抄送密送、主题、正文和附件。外链只能预填可编辑草稿。人工确认绑定指定版本。服务端复核身份和政策，锁定草稿，在交给上游前按邮箱、草稿和版本持久化唯一操作，跨设备与幂等键生效。唯一性约束不随 24 小时缓存失效。重复提交返回同一操作 ID。
- 202 后状态从 queued 到 sending，再到 sent、failed 或 unknown。GET `sends/s1`，首次响应丢失时 GET `sends?draft_id=d1&version=3`。操作记录随草稿保留。sent 只证明上游接受。明确未接受才标 failed 并解除编辑锁，重试须新版本并再次确认。unknown 可能已交给上游，保留记录与锁定草稿，提示人工核实。超时、状态不明或查不到结果均禁止自动重发。

## 通知与兼容

有 sync 和 notifications 时，当前设备按邮箱 POST `subscriptions`。服务端将 APNs 令牌绑定设备与注册客户端。同设备同邮箱新登记替代旧订阅，expires_at 前和令牌变更时重新登记。DELETE `subscriptions/n1` 关闭。自定义唤醒数据仅含不透明 event_id。默认通用提醒，回前台即使没收到推送也补拉。解锁、核权且取信成功后才显示详情。

API 错误包含 error.code、retryable 和 request_id。OAuth 表单错误使用字符串 error。不得回显凭据或正文。400 修正输入，401 刷新一次再失败则重授权，403 停止并核权，404 视为不可见。409 核对键冲突，410 重建游标，412 重取版本，413 缩小附件。429 遵循 Retry-After 秒数。5xx 读请求退避，写请求先查结果。重试提示不能覆盖发信安全规则。

忽略未知响应字段，未声明的能力（x-capability）默认关闭，x-required-scopes 必须全部满足，未知状态保守处理。v1 仅增可选项。破坏性变化并行提供新版并公告迁移及退役日期。

## 最小客户端与合成回环

[Python 示例](examples/client.py)只用标准库。按发现结果拼接相对路径，不跟随 302。浏览器处理用户交互，将最终 Location 交回客户端。注册值、凭据和游标均从本次会话取得。JSON 中的固定值仅供校验，每次授权都要重新生成 state 和 verifier。创建草稿后 GET `drafts/{id}` 核对内容，直接发送用当前版本（本例为 `"1"`）。只有完成示例中的编辑和上传后才用 `"3"`。

**合成服务测试专用。** 客户端为 `test`，回调为实例根地址加 `callback`。仅选个人邮箱 a，勾选 mail.read、mail.draft、mail.send。浏览器先看到 HTML，用户同意后才返回 302。发信还要在已登录的 `client-web/devices` 页面找到 token 响应里的 device_id，输入草稿 ID，复核收件人、正文与版本并确认，60 秒内提交。403 时先核查授权和确认状态。此 Web 步骤未纳入 v1，不能依据 send 能力推断如何确认。生产客户端不得自动点击或探测发送。

[验收记录与限制](examples/NOTES.md)列出实测范围。运行下方离线校验后，可用已缓存 Go 依赖、Go 1.24 和受信任的合成服务端源码复现。两项测试要求兼容的服务端提供 internal/httpapi 的 startPilot 和 cmd/mailhub 的个人模式测试辅助函数。个人测试使用真实 Web 表单、临时合成登录信息和本地账号，跳过上游身份核验及投递。脚本用 Go overlay 加载测试，不改服务端源码。只在测试进程内信任该次回环证书。

```sh
# From the protocol/ directory with the Python environment activated
umask 077
export TMPDIR="$HOME/.tmp/letterroost-check-$(date -u +%Y%m%d)"
mkdir -p "$TMPDIR"
sh _loopback/test.sh ..
```

## 离线校验

进入本目录，在独立 Python 3.11+ 环境运行以下命令。

```sh
python -m pip install -r requirements.txt
python check.py
```

安装需要依赖包，校验本身无需服务端。交互按 operationId 定位，参数与正文已经解码，省略 Bearer 凭据，二进制样例用 ASCII 字节表示。各用例独立，含替代失败情形。脚本检查 OpenAPI、数据结构、部分跨请求约束及反例。另测回调重复参数、片段及同时返回成功和错误的情况。

Adapted from [LetterRoost contributors, client protocol](https://github.com/nil-err/letterroost-protocol) under [CC BY 4.0](LICENSES/CC-BY-4.0.txt). Local test paths were updated for this repository.
