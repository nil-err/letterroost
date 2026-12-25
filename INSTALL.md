# 在本机安装与升级信巢

## 安装准备

以 Linux 为例，准备 Go 1.24 以上、Node.js 24、Python 3.11 以上版本、npm、Bash、OpenSSL 和支持硬链接的本地文件系统。恢复演练还需 GNU cp 和 sqlite3。使用普通用户，给数据库、归档和备份预留空间。从审核过的源码根目录执行以下命令，首次构建需要依赖缓存或访问 Go 模块代理和 npm 仓库。安装目录应位于源码树外。

```bash
set -eu
umask 077
dest="$HOME/letterroost-trial"
mkdir "$dest"
(cd web && npm ci --ignore-scripts && npm run build)
CGO_ENABLED=0 go build -mod=readonly -trimpath -buildvcs=false -o "$dest/mailhub" ./cmd/mailhub
cp LICENSE GO-NOTICES.txt web/public/WEB-NOTICES.txt web/dist/source.tar.gz "$dest/"
mkdir -p "$dest/internal/clientapi"
cp internal/clientapi/reset-after-restore.sql "$dest/internal/clientapi/"
cd "$dest"
```

构建前审查 [SOURCE_FILES](SOURCE_FILES) 及所列文件内容，确保包含全部对应源码且未夹带私密配置。构建脚本仅打包清单内的文件。始终从干净源码先构建 Web，再编译服务端。构建完成到编译之间不得改动源码。不要复用旧 dist。启动后从服务基址下载 `source.tar.gz`，与本地同名文件用 `cmp` 核对。代理应保留相对路径和匿名下载。修改后须更新清单、重建并再次核验。

## 首次启动

确认安装包来源与摘要，将二进制和对应源码包、项目许可及两份第三方声明保存在同一私有目录，进入该目录运行。以下 Bash 命令适用于 Linux 和一次性空实例。关闭命令跟踪，避免在共享终端中操作。

```bash
set -e
set +x
umask 077
./mailhub version
mkdir trial-data
read -rs -p 'Admin password: ' password
printf '\n'
MAILHUB_ADMIN_PASSWORD_HASH=$(printf '%s\n' "$password" | ./mailhub hash-password)
unset password
MAILHUB_MASTER_KEY=$(openssl rand -base64 32)
export MAILHUB_ADMIN_PASSWORD_HASH MAILHUB_MASTER_KEY
./mailhub serve --listen 127.0.0.1:8080 --data-dir ./trial-data --disable-sync
```

另开终端在相同目录运行 `./mailhub healthcheck`，访问 http://127.0.0.1:8080/ 并以默认用户 `admin` 登录。试用实例仅导入合成数据。停止后关闭试用 shell。上述密钥随 shell 退出而丢失。

长期实例须在首次启动前生成并在密钥管理器中保存独立的主密钥、管理员密码哈希和已配置的其他秘密。每次启动从相同的私密环境注入，勿重复运行随机生成步骤。主密钥遗失会导致已加密的账号凭据无法解密。Webhook 默认禁止投递至私网/回环地址（与安全说明一致）；仅当明确需要推送至受信任本机或内网 Webhook 服务时，显式设置 `MAILHUB_WEBHOOK_ALLOW_PRIVATE=true`（云元数据地址 `169.254.169.254`、`100.100.100.200`、`fd00:ec2::254` 仍永久封禁）。当反向代理不在本机回环地址（如 Docker 桥接网络）时，显式设置 `MAILHUB_TRUSTED_PROXIES`（如 `172.17.0.1/32`）以授权 `X-Forwarded-Host`/`X-Forwarded-Proto`。请参阅[安全说明](SECURITY.md)。

## Web 两步验证

普通 Web 登录后，打开「设置」中的「安全设置」。首次绑定要再次输入管理员密码，换绑还要输入旧验证器的新动态码。用验证器扫描页面上的二维码或手动输入密钥，在 5 分钟内提交新验证器的六位动态码。确认前保留旧条目。取消、超时或服务重启会使待确认的绑定失效，原设置继续有效。成功后所有网页与 iOS 会话失效，请等下一组动态码再登录。请妥善保管验证器备份，丢失旧验证器且没有备份时无法在线换绑。

未配置动态码的实例仍能用密码登录普通 Web。升级时请保留原 `MAILHUB_ADMIN_TOTP_SECRET`，普通 Web 会在尚未绑定时导入该值。绑定后以数据库中的加密状态为准，移除环境变量不会关闭验证，保留旧值也不会覆盖新绑定。独立实验入口不提供绑定页面。请保持 `MAILHUB_ADMIN_USER` 和主密钥不变，恢复旧快照也会回退验证器和动态码使用记录，重新开放前须在隔离环境核对。

## 切换前核验主密钥

全新空实例没有可核对的历史密文，按首次启动流程保存新密钥。已有实例升级或恢复时，先在隔离环境用候选程序核验停机备份的独立副本。关闭命令跟踪，从密钥管理器向环境变量 `MAILHUB_MASTER_KEY` 注入原密钥（32 字节的 Base64 或 64 位十六进制表示），切换时沿用同一份配置。不要在命令行写密钥。

`check-master-key` 要求 `--data-dir` 下已有静止的 `db/mailhub.sqlite`。它只读解密所有账号凭据（含 OAuth）、Webhook 密钥及已初始化的 Web 验证器状态（须沿用原管理员用户名），跳过空字段，不启动服务、不迁移、不验证外部登录。健康检查、管理员登录和凭据存在标志均无法证明密钥匹配。

- 退出 0 表示至少一条密文且全部通过。仍须做恢复演练。
- 退出 3 表示已有库无密文，无法核验。暂停自动切换，人工核对备份来源、账号与 Webhook 是否确实都未保存秘密，以及原密钥记录。不能据此当作新装。
- 退出 1 表示密钥缺失、格式错误、至少一条解密失败，或快照不可读。退出 2 表示参数错误。停止切换，检查原密钥和快照，重新制作一致副本再核验。遇到 WAL、SHM 或回滚日志时不要手动删除文件强行通过。不要重生成密钥或覆盖凭据。

## 一致备份与恢复演练

1. 暂停任务，停止服务与所有导入进程。确认磁盘空间充足。以下示例要求目标路径尚不存在，使用 GNU cp 在同一条命令中保留跨目录硬链接。把备份放在数据目录外的加密存储中。

```sh
set -e
umask 077
mkdir backup
./mailhub backup-db --data-dir ./trial-data --output ./backup/mailhub.sqlite
cp -a trial-data/archive trial-data/collections trial-data/drafts backup/
```

2. 确认输出含 `integrity=ok`。v0.2.1 起，`backup-db --output` 默认拒绝已有目标。确认需要替换已有普通文件时，再显式传入 `--overwrite`。若需将轮转快照写到热盘之外的目录并控制保留份数，可传入 `--out-dir`（或环境变量 `MAILHUB_BACKUP_DIR`）与 `--keep`（或环境变量 `MAILHUB_BACKUP_KEEP`，支持 `1` 及以上；默认写入 `<data-dir>/db/snapshots` 保留 3 份）。快照只包含 SQLite，备份完成后会顺带执行一次 `wal_checkpoint(TRUNCATE)` 释放 WAL 空间。升级历史数据后如需为纯 HTML 邮件回填全文搜索索引，可运行幂等维护命令 `./mailhub reindex-fts --data-dir ./trial-data`（支持 `--dry-run` 预检）。核验所有文件数量、大小与 SHA-256，另存运行版本、配置和加密保护的密钥备份。保留原实例。
3. 在隔离、禁止外联的环境恢复到空目录，不带入旧数据库的 WAL 或 SHM 文件。注入匹配的配置及密钥。**有实验设备的 v6 及更新版本恢复副本必须在验密后、启动前执行下方实验设备失效步骤。v7 及更新版本且已初始化验证器状态（由服务启动过至少一次）的恢复副本必须在启动前执行 `revoke-sessions`；v6 及以前快照尚无 `web_authenticator` 表，跳过 `revoke-sessions` 直接用新版启动（首次启动会自动迁移并生成新会话纪元）**，见[会话失效](#会话失效)。

```sh
set -e
umask 077
mkdir restored restored/db
cp -a backup/mailhub.sqlite restored/db/
cp -a backup/archive backup/collections backup/drafts restored/
./mailhub check-master-key --data-dir ./restored || exit $?
# 恢复 v6 及更新版本的副本时先执行。仅对已核实的恢复副本操作，切勿指向原库或原备份。
# v5 及以前没有持久设备，跳过下面两行。
counts=$(sqlite3 -bail ./restored/db/mailhub.sqlite < internal/clientapi/reset-after-restore.sql) || exit 1
test "$counts" = '0|0|0' || exit 1
# 恢复 v7 及更新版本且已初始化验证器状态的副本时执行：使快照中的全部网页与 iOS 会话失效。
# v6 及以前快照无 web_authenticator 表，跳过下一行（直接启动新版会自动迁移并生成新会话纪元）。
./mailhub revoke-sessions --data-dir ./restored
./mailhub serve --listen 127.0.0.1:8081 --data-dir ./restored --disable-sync
```

4. 运行 `./mailhub healthcheck --url http://127.0.0.1:8081/health`。登录后比对账号、目录、消息计数和草稿，按正文检索并下载原件，核对摘要。检查待发任务和 Webhook 队列。演练副本保持隔离。

## 会话失效

网页与 iOS 会话是有效期 7 天的签名令牌。以下操作会让已签发的会话立即失效，客户端需要重新登录：

| 操作 | 影响范围 |
| --- | --- |
| 退出登录 | 仅当前会话。被复制走的旧 Cookie 立即失效，重启后依然失效 |
| 修改 `MAILHUB_ADMIN_PASSWORD_HASH` 后重启 | 全部网页与 iOS 会话 |
| 在安全设置中换绑验证器 | 全部网页与 iOS 会话 |
| 恢复旧快照后执行 `revoke-sessions` | 快照中的全部会话 |

修改管理员密码：用 `./mailhub hash-password` 生成新哈希，更新运行环境中的 `MAILHUB_ADMIN_PASSWORD_HASH` 后重启。启动时检测到密码哈希与库内记录不一致，会自动吊销此前签发的全部会话，并在日志中记录一条警告。库内只保存由主密钥派生的密码指纹，不保存密码或可还原密码的信息。从 v0.2.0 升级后的首次启动只登记指纹，不会吊销现有会话。

**恢复旧数据库快照会让此前已失效的会话重新有效。** 快照里保存着签发这些会话时的状态，仅凭库内数据无法区分正常重启与快照回退。因此恢复旧快照后、启动服务前，必须执行：

```sh
./mailhub revoke-sessions --data-dir ./restored
```

该命令需要通过环境变量提供原 `MAILHUB_MASTER_KEY`（以及自定义过的 `MAILHUB_ADMIN_USER`）。它只改写验证器状态中的会话纪元，不改动邮件、草稿、验证器密钥和账号凭据，也不升级数据库结构或改变日志模式，执行后快照仍可通过只读验证。

该命令只适用于停机后、没有进程访问的 **v7 及更新版本**离线快照，且需要快照已初始化验证器状态（数据库已被服务启动过至少一次）。v6 及以前快照尚未建立 `web_authenticator` 表，或从未启动过服务的数据库没有可吊销的会话，命令会拒绝执行（此类快照直接跳过本命令并用新版启动即可，首次启动会自动创建新会话纪元）。主密钥错误、管理员用户名不匹配或状态无法解密时，命令同样拒绝执行，且不改动快照的任何字节。

命令在打开数据库前检查 WAL、SHM 或回滚日志，存在任一侧文件时拒绝执行。该检查与后续写入之间没有文件锁，不能替代停机：请务必先停止服务并确认没有其他进程访问该目录，再执行命令。正常重启不需要运行该命令。

## 升级与回退

记录旧版本、启动参数和配置，保留旧二进制与完整停机备份。先用新版本在隔离恢复副本演练，启动时可能自动更新数据库结构。核对上述项目和导入映射后再安排切换，确保只有一个实例处理任务。失败时停新服务，保留故障现场，使用旧二进制、匹配配置与升级前完整备份恢复到另一空目录。不要用旧程序直接打开升级后的库。恢复前单独核对切换后的新增邮件和不确定的投递结果，避免遗漏或重复发送。

## 隔离的客户端实验

普通 `serve` 默认关闭 Client API。`--disable-sync` 只控制后台 IMAP 同步，不能隔离外联。仅在断网合成环境用 [进程回归](internal/clientapi/README.md#进程回归) 自动准备专用目录、临时证书和虚构账号。实验命令为 `mailhub serve --client-lab --listen 127.0.0.1:端口 --data-dir 专用目录`。禁止代理转发、使用实际数据目录或接入上游凭据。

实验副本按上述流程停机、备份、验密、清授权并核对计数。在启动副本前放回实验 TLS 证书和私钥，保留原回环地址、端口及注册参数。将步骤 3 的普通启动命令换成实验命令，健康检查使用同端口 HTTPS 并仅在本次进程信任实验自签证书。实验模式不提供普通 Web 收发、账号管理、MCP 或 Webhook 路由。自动回归检查原件、快照和模拟发送记录。常规实例仍需单独完成步骤 4 的全部检查。

## SQLite 迁移与实验设备恢复

用旧版本对升级前的库执行备份和验证。新版只读结构检查和快照验证要求至少 v7，不能用它们直接验证 v5 或 v6。独立的 `check-master-key` 不迁移数据库。可在停机副本用 `sqlite3 -readonly ./restored/db/mailhub.sqlite 'SELECT max(version) FROM schema_migrations'` 核对版本。新版首次可写打开会按需追加迁移 6 `client_device_grants` 和迁移 7 `web_authenticator`，即使实验接口关闭也会建表。v0.2.1 追加迁移 8，为按草稿查找发送记录建立索引；追加迁移 9，建表 `web_session_revoked` 记录已退出登录的会话。v7 快照仍可只读验证。v5 的进程内设备需重新授权。

**恢复旧快照会回退撤销和轮换记录。** 单靠库内数据无法辨别正常重启与快照回退。网页与 iOS 会话用 `revoke-sessions` 处理，见[会话失效](#会话失效)。实验设备使用上面的 SQLite 命令清除恢复副本全部实验设备，外键级联清除旧刷新令牌摘要和增量游标。要求命令成功且三项计数均为零，否则保持离线。脚本不改邮件、草稿或模拟发送记录。正常重启不要运行该脚本。恢复演练时复查旧访问令牌返回 401、旧刷新令牌返回 invalid_grant，重新授权后旧游标返回 410，再重建快照并核对发送记录。不要依据旧快照自动重发。此流程只处理 Client API，其他身份与密钥按各自恢复流程处理。


## 个人客户端试用的边界

普通服务无需设置客户端参数。独立的 `--client-personal` 入口还要求 TOTP、专用 HTTPS 地址、证书、已有 OAuth 绑定和私有状态目录。客户端填写服务基址后由浏览器完成登录与授权。请参阅[模式及授权范围](internal/clientapi/README.md)。默认只读，另开 `--client-self-send` 可触发真实网络操作及本人投递。不要在离线演练中启用。普通备份命令不覆盖独立状态目录、证书和配置。独立状态库的恢复及撤权需单独验证，切勿直接上线旧副本。
