# LetterRoost v1 · 信巢本地联调

接口草案版本 0.2.0-draft。普通 `serve` 不挂载 v1。合成实验与个人内测互斥，均须显式启用。

## 隔离个人内测扩展

- `--client-personal <账户 ID>` 与 `--client-state <私有目录>` 必须同时设置。使用专用 HTTPS Origin、独立监听地址和对应证书，`MAILHUB_PUBLIC_BASE_URL` 支持如 `https://pilot.example.invalid/hub/` 的路径前缀。私有目录须在 `--data-dir` 外，权限 0700，含 `client.crt` 与 `client.key`。不信任转发头，不挂载普通 Web、MCP、供应商 OAuth、远端清理、Webhook 或后台轮询。单进程使用，避免同一状态目录并发多开。
- 仅此入口注册 `letterroost-ios` 和精确回调 `letterroost-ios://oauth/callback`。普通协议和实验服务仍仅允许 HTTPS 回调。设备每次生成独立的 32 字节随机 state 和 verifier，使用无填充 base64url 与 PKCE S256。授权和设备页支持浏览器密码、TOTP 登录，登录后逐项授权。授权码限 60 秒一次使用。回调只带 state 和 code 或错误，设备必须核对 state。不要跟随 API 重定向。
- 归档库最低 v5，以只读连接查询。仅允许绑定 Google OAuth 的单个个人 Gmail 主地址，拒绝工作、禁用、绑定变化和跨户访问。设备先只选 `mail.read`，读取该绑定最新 50 封归档的列表、详情、目录和增量。不读取附件原件，不改标记。独立的 `pilot/client.sqlite` 保存设备、游标、邮件 ID 及摘要、草稿正文和发送记录。保留状态目录供重启使用，禁止将其当作可随意重建的缓存。
- 另开 `--client-self-send` 后，需额外授权 `mail.draft` 和 `mail.send`。只支持 `identity_id=self`、唯一精确本人 To、空 Cc/Bcc、无附件的新纯文本草稿。在 `client-web/devices` 按设备及草稿 ID 检查并确认该版本，60 秒内提交。重启、换设备或改稿均须重新确认。关闭写开关重启会废止带写权限的设备授权。
- 服务端复用既有 Gmail OAuth 绑定，按需在内存刷新并核对 Google 已验证地址，再经 XOAUTH2 使用固定的 Gmail SMTP 465 和 IMAP 993。不会写回凭据，需要刷新时依赖既有 Google 客户端配置。发送前先持久锁定该版本。SMTP 接受才记为 `sent`，其余投递错误和重启时的未决操作保守记为 `unknown`，只查 `sends/{id}` 或 `sends?draft_id=…&version=…`，不得补发。
- 普通列表来自只读归档。开写后的显式 `messages?account_id=…&folder_id=inbox` 只读选择上游 INBOX，用 BODY.PEEK 取最近五个 UID 号位（从 max(1, UIDNEXT − 5) 到 UIDNEXT − 1，空号不补）。仅在此窗口内按不同 UID 统计本人单发单收、无抄送或密送的纯文本信。主题与解码正文相同的多个 UID 即使原文哈希相同或仅一份入库也不能证明唯一。
- 用 SHA-256 关联非 Sent 归档，核对唯一发件人、主题和正文。仅去掉一组 SMTP 末行 CRLF 并统一换行，保留其他空白。多段 MIME、解码失败、归档裁掉空白或证据不足时无法核实。归档延迟、超出窗口或原文字节不同也可能没有匹配，不能据此断定投递失败。核验不改变发送状态。
- 本地合成回归使用 `go test -p 1 -race -count=1 -run '^TestPersonal' ./cmd/mailhub`。只用回环 TLS、合成归档和 SMTP、IMAP 替身，无须 Google 账号或真机。

## 合成实验

下文仅适用于 `--client-lab` 和合成测试夹具，无需任何上游凭据。

## 进程回归

在断网 Linux 环境从仓库根目录执行。使用本机已有的 Go 依赖和 Web 构建产物、Python 3、OpenSSL、GNU cp、支持外键和 FTS5 的 sqlite3。将 TMPDIR 设为本次任务的私有临时目录，权限 0700。测试使用随机回环端口，首次启动后始终复用该端口。未指定二进制时进程测试会跳过。

```sh
set -eu
umask 077
: "${TMPDIR:?set a private absolute temporary directory}"
export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOMAXPROCS=2
lab_dir=$(mktemp -d "$TMPDIR/lab.XXXXXXXX")
export LETTERROOST_LAB_BINARY="$lab_dir/mailhub"
CGO_ENABLED=0 go build -mod=readonly -trimpath -buildvcs=false -o "$LETTERROOST_LAB_BINARY" ./cmd/mailhub
go test -race -p 1 -count=1 -v -run 'TestClientLab|TestCLIHashPasswordAndServe|TestMigrationV5ToV6|TestClientV1' ./cmd/mailhub ./internal/db ./internal/httpapi
```

- Go 测试仅预置一个合成个人邮箱 `lab@example.invalid`、身份和一封邮件。验密样本是加密的虚构用户名。独立的 `cmd/mailhub/testdata/client_lab.py` 使用临时密码、TOTP 和自签证书，通过真实 CLI 进程的 HTTPS 接口取得全部会话、设备和游标。测试结束由 Go 清理临时实例。
- 实验服务要求数据目录中的 `client-lab.crt` 和 `client-lab.key`、唯一账号 `lab`、空 IMAP/SMTP 主机及字面回环 IP。拒绝转发头、异常 Host、工作账号和其他邮箱。固定客户端 `lab`，回调为本实例 HTTPS 根地址加 `/callback`。客户端只检查 302 目标和 state，禁止跟随。服务只接受真实登录、健康检查和 Client API 相关路由，不启动同步、Webhook 或 SMTP。下方的 `mock-session` 仅存在于 Go 测试夹具。
- 自动化脚本在合成实例中模拟用户选择范围、确认授权和核对发送版本。校验错误密码、缺少 TOTP、跨源登录、无 Origin 授权、未登录、重用授权码、仅凭 Cookie 读信和未确认发送均失败。S256 换令牌后建快照，确认模拟发送，正常停机再启动并刷新令牌，按旧游标只收到一个新增事件。
- 第二次停机执行 `backup-db` 并复制归档、目录和草稿，核对文件大小和 SHA-256。原库重启验证增量重放与续读，然后 Web 撤权并再次重启核验。恢复到空目录，按 [INSTALL](../../INSTALL.md#sqlite-v6-与实验设备恢复) 验密并执行原 SQL。三表计数从 `1|1|2` 变为 `0|0|0`。在相同注册参数下旧访问令牌返回 401、刷新返回 400 `invalid_grant`，重新授权后两个旧游标均返回 410，重建快照可读两封信，原件字节和模拟发送记录一致。

## 本地验证 / Local integration

从仓库根目录运行。下面的命令假设依赖已在本机缓存。测试版只监听随机回环端口，使用临时 SQLite、归档及模拟 Web 身份。第二条命令开启两分钟联调窗口，最长五分钟。

```sh
export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOMAXPROCS=2
go test -p 1 -race -count=1 -run '^TestClientV1' ./internal/httpapi
LETTERROOST_TEST_WINDOW=2m go test -p 1 -count=1 -v -run '^TestClientV1Loopback$' ./internal/httpapi
```

1. Use the printed HTTPS loopback base ending in `/hub/`. Limit trust in the Go test certificate to this fixture. Keep redirects disabled. Resolve all paths relative to the base. Discover `.well-known/mailhub`. The fixed public client is `test`, with redirect URI **base + callback**. Never log URLs containing authorization parameters, credentials or message content.
2. In the synthetic browser only, POST `mock-session` with the matching Origin and retain the session cookie. Open `oauth/authorize` with S256, random state and verifier as specified. Choose mailbox `a`, grant `mail.read` and individually check the other scopes needed. Capture the exact 302 Location without following it. Verify state, exchange the code at `oauth/token`, and use only the access token on `api/v1/`. Mailbox `b` tests isolation. Work is excluded.
3. Optional QR flow uses `client-web/devices` with HTML Accept. Select the account, show its QR, then go back. For a headless test, POST form field `account_id` to `client-web/pair` with JSON Accept instead. Append only the scanned reference as `pairing_ref` to the phone authorization request. Refresh the desktop device list, open the pending request, compare account, scopes and ten challenge characters, and approve. Continue on the phone to receive the redirect. JSON clients GET `client-web/continue?id=<continue>` until the 302. The QR expires after 120 seconds.
4. Fetch `accounts`, then `messages?account_id=a`, read the synthetic message and save the final sync cursor. Create a reply draft with identity `ia`. On `client-web/devices`, enter its ID under the correct device and review the entire message. Confirm the version, then POST `drafts/{id}/send` within 60 seconds with the matching version and a fresh key. Query `sends/{id}` and `changes?cursor=…`. Only a local sent copy is produced. Revoke the device on the Web page or POST the refresh token to `oauth/revoke`.

## 已实现的范围和限制

- 单实例、单个预注册公共客户端。每次授权一个个人邮箱，必须显式勾选 mail.read。扫码和发送确认使用额外的 Web 交互页。工作邮箱拒绝全部访问。旧 Web、MCP、供应商 OAuth 与本接口使用不同的认证入口。
- 配对、授权码、Web 发送确认和未完成快照的 next_page 只存在进程内。重启后重新配对或确认，分页收到 410 时重新建快照。未做动态注册、多实例并发、限流或事件压缩。扫码图像使用 BSD 许可的 rsc.io/qr。
- 邮件、附件、原件、标记、快照和增量使用候选版 SQLite 与本地归档。变更日志由消息触发器与目录事务写入。快照保存完整摘要集，游标有效一小时，只适合小样本。自定义目录与草稿及其附件单独落库，尚未与旧版 Web 目录硬链接或草稿互通。未实现通知订阅，不声明 notifications。
- 唯一发送操作、草稿锁和重放结果先提交，再模拟结果。正常路径复用 ComposeMIME 和 IngestLocal，禁用规则和 Webhook。UnknownDelivery 模拟结果不明，保留锁定，禁止重投。中断后重建实例将未决操作标记 unknown。未接真实 SMTP、IMAP、OAuth、APNs，未模拟明确拒收后的解锁重试。未验证真机扫码、完整第三方客户端或生产部署。仅在独立临时数据库启用，测试结束后不保留实例。

## 持久授权和增量同步

- 迁移 6 在 `internal/db/migrations.go` 追加 `client_grants`、`client_used_refresh` 和 `client_cursors`。仅显式设置 ClientV1 才安装原有事件触发器。曾启用的库保留日志和触发器。设备绑定实例、client_id、精确回调和邮箱，读写时重查 Accounts 白名单、个人邮箱状态和授权范围。更换监听端口时，交互夹具的回调会变化，续用设备须保持注册参数一致。
- SQLite 仅保存随机访问令牌、刷新令牌和增量游标的 SHA-256 摘要。访问令牌有效 900 秒，刷新闲置 30 天或授权满 90 天失效。刷新操作同事务替换两枚令牌并登记旧摘要。重放旧刷新令牌会撤销整台设备，其他设备独立。撤销和到期清理级联删除增量游标。
- 无筛选末页的 sync_cursor 与每页 next_cursor 绑定设备、邮箱和事件序号，和查询同事务提交，一小时内可重放。正常重启沿用原库和注册参数，401 时刷新一次，410 时保留草稿和待提交操作并重建快照。恢复旧库须执行[离线失效步骤](../../INSTALL.md#sqlite-v6-与实验设备恢复)。
- 在仓库根目录离线执行 `go test -race -p 1 -count=1 -run 'TestMigrationV5ToV6|TestClientV1' ./internal/db ./internal/httpapi`。测试在回环端口重建 HTTP 服务、归档管理器和数据库连接，使用合成时钟验证边界，并从实际 SQLite 备份副本演练失效。未覆盖断电或多实例。
