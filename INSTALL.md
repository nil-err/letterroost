# 在本机安装与升级信巢

## 快速使用 Docker Compose

仓库根目录提供开箱即用的 [docker-compose.example.yml](docker-compose.example.yml) 与 [.env.example](.env.example)：

1. 复制 `.env.example` 为 `.env`，按注释生成并填入 `LETTERROOST_MASTER_KEY`（32 字节 Base64）与 `LETTERROOST_ADMIN_PASSWORD_HASH`（可通过容器内 `mailhub hash-password` 生成）。
2. 复制 `docker-compose.example.yml` 为 `docker-compose.yml`，根据反代网络确认端口与 `LETTERROOST_TRUSTED_PROXIES`。
3. 运行 `docker compose up -d`，执行 `docker compose exec letterroost /usr/local/bin/mailhub healthcheck` 核验。

所有 `LETTERROOST_*` 环境变量均自动回退兼容历史 `MAILHUB_*` 命名；已有实例无需修改环境变量即可平滑升级。

## 从源码构建安装

以 Linux 为例，准备 Go 1.24 以上、Node.js 24、Python 3.11 以上版本、npm、Bash、OpenSSL 和支持硬链接的本地文件系统。恢复演练还需 GNU cp 和 sqlite3。使用普通用户，给数据库、归档和备份预留空间。从审核过的源码根目录执行以下命令，安装目录应位于源码树外。

```bash
set -eu
umask 077
dest="$HOME/letterroost-trial"
mkdir "$dest"
(cd web && npm ci --ignore-scripts && npm run build)
CGO_ENABLED=0 go build -mod=readonly -trimpath -buildvcs=false -o "$dest/mailhub" ./cmd/mailhub
cp LICENSE GO-NOTICES.txt web/public/WEB-NOTICES.txt web/dist/source.tar.gz "$dest/"
cd "$dest"
```

构建前审查 [SOURCE_FILES](SOURCE_FILES) 及所列文件内容，确保包含全部对应源码且未夹带私密配置。构建脚本仅打包清单内的文件。始终从干净源码先构建 Web，再编译服务端。启动后从服务基址下载 `source.tar.gz`，与本地同名文件用 `cmp` 核对。代理应保留相对路径和匿名下载。修改后须更新清单、重建并再次核验。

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
LETTERROOST_ADMIN_PASSWORD_HASH=$(printf '%s\n' "$password" | ./mailhub hash-password)
unset password
LETTERROOST_MASTER_KEY=$(openssl rand -base64 32)
export LETTERROOST_ADMIN_PASSWORD_HASH LETTERROOST_MASTER_KEY
./mailhub serve --listen 127.0.0.1:8080 --data-dir ./trial-data --disable-sync
```

另开终端在相同目录运行 `./mailhub healthcheck`，访问 `http://127.0.0.1:8080/` 并以默认用户 `admin` 登录。

Webhook 单次投递默认超时 30 秒。可用 `LETTERROOST_WEBHOOK_TIMEOUT` 设置 20 秒到 1 分钟的时长（如 `45s`），格式错误或超出范围时使用默认值。拨号和 TLS 握手分别最多 10 秒。

长期实例须在首次启动前生成并在密钥管理器中保存独立的主密钥、管理员密码哈希和已配置的其他秘密。每次启动从相同的私密环境注入，勿重复运行随机生成步骤。主密钥遗失会导致已加密的账号凭据无法解密。Webhook 默认禁止投递至私网/回环地址（与安全说明一致）；仅当明确需要推送至受信任本机或内网 Webhook 服务时，显式设置 `LETTERROOST_WEBHOOK_ALLOW_PRIVATE=true`（云元数据地址 `169.254.169.254`、`100.100.100.200`、`fd00:ec2::254` 仍永久封禁）。当反向代理不在本机回环地址（如 Docker 桥接网络）时，显式设置 `LETTERROOST_TRUSTED_PROXIES`（如 `172.17.0.1/32`）以授权 `X-Forwarded-Host`/`X-Forwarded-Proto`。请参阅[安全说明](SECURITY.md)。

## Web 两步验证

普通 Web 登录后，打开「设置」中的「登录安全与验证器」。首次绑定要再次输入管理员密码，换绑还要输入旧验证器的新动态码。用验证器扫描页面上的二维码或手动输入密钥，在 5 分钟内提交新验证器的六位动态码。确认前保留旧条目。取消、超时或服务重启会使待确认的绑定失效，原设置继续有效。成功后所有网页与 iOS 会话失效，请等下一组动态码再登录。请妥善保管验证器备份。

未配置动态码的实例仍能用密码登录普通 Web。升级时请保留原 `LETTERROOST_ADMIN_TOTP_SECRET`（或 `MAILHUB_ADMIN_TOTP_SECRET`），普通 Web 会在尚未绑定时导入该值。绑定后以数据库中的加密状态为准。请保持管理员用户名和主密钥不变，恢复旧快照也会回退验证器和动态码使用记录，重新开放前须在隔离环境核对。

## 切换前核验主密钥

全新空实例没有可核对的历史密文，按首次启动流程保存新密钥。已有实例升级或恢复时，先在隔离环境用候选程序核验停机备份的独立副本。关闭命令跟踪，从密钥管理器向环境变量 `LETTERROOST_MASTER_KEY`（或 `MAILHUB_MASTER_KEY`）注入原密钥（32 字节的 Base64 或 64 位十六进制表示），切换时沿用同一份配置。不要在命令行写密钥。

`check-master-key` 要求 `--data-dir` 下已有静止的 `db/mailhub.sqlite`。它只读解密所有账号凭据（含 OAuth）、Webhook 密钥及已初始化的 Web 验证器状态（须沿用原管理员用户名），跳过空字段，不启动服务、不迁移、不验证外部登录。

- 退出 0 表示至少一条密文且全部通过。仍须做恢复演练。
- 退出 3 表示已有库无密文，无法核验。暂停自动切换，人工核对备份来源和原密钥记录。
- 退出 1 表示密钥缺失、格式错误、至少一条解密失败，或快照不可读。退出 2 表示参数错误。遇到 WAL、SHM 或回滚日志时不要手动删除文件强行通过。

## 一致备份与恢复演练

1. 暂停任务，停止服务与所有导入进程。确认磁盘空间充足。以下示例要求目标路径尚不存在，使用 GNU cp 在同一条命令中保留跨目录硬链接。把备份放在数据目录外的加密存储中。

```sh
set -e
umask 077
mkdir backup
./mailhub backup-db --data-dir ./trial-data --output ./backup/mailhub.sqlite
cp -a trial-data/archive trial-data/collections trial-data/drafts backup/
```

2. 确认输出含 `integrity=ok`。`backup-db --output` 默认拒绝已有目标，显式传入 `--overwrite` 才会替换普通文件。若需将轮转快照写到热盘之外的目录并控制保留份数，可传入 `--out-dir`（或环境变量 `LETTERROOST_BACKUP_DIR` / `MAILHUB_BACKUP_DIR`）与 `--keep`（或环境变量 `LETTERROOST_BACKUP_KEEP` / `MAILHUB_BACKUP_KEEP`）。备份完成后会自动执行一次 `wal_checkpoint(TRUNCATE)` 释放 WAL 空间。升级历史数据后如需为纯 HTML 邮件回填全文搜索索引，可运行幂等维护命令 `./mailhub reindex-fts --data-dir ./trial-data`（支持 `--dry-run` 预检）。
3. 在隔离、禁止外联的环境恢复到空目录，不带入旧数据库的 WAL 或 SHM 文件。注入匹配的配置及密钥。**v7 及更新版本且已初始化验证器状态（由服务启动过至少一次）的恢复副本必须在启动前执行 `revoke-sessions`**，见[会话失效](#会话失效)。

```sh
set -e
umask 077
mkdir restored restored/db
cp -a backup/mailhub.sqlite restored/db/
cp -a backup/archive backup/collections backup/drafts restored/
./mailhub check-master-key --data-dir ./restored || exit $?
# 恢复 v7 及更新版本且已初始化验证器状态的副本时执行：使快照中的全部网页与 iOS 会话失效。
./mailhub revoke-sessions --data-dir ./restored
./mailhub serve --listen 127.0.0.1:8081 --data-dir ./restored --disable-sync
```

4. 运行 `./mailhub healthcheck --url http://127.0.0.1:8081/health`。登录后比对账号、文件夹、消息计数和草稿，按正文检索并下载原件，核对摘要。检查待发任务和 Webhook 队列。演练副本保持隔离。

## 会话失效

网页与 iOS 会话是有效期 7 天的签名令牌。以下操作会让已签发的会话立即失效，客户端需要重新登录：

| 操作 | 影响范围 |
| --- | --- |
| 退出登录 | 仅当前会话。被复制走的旧 Cookie 立即失效，重启后依然失效 |
| 修改管理员密码哈希后重启 | 全部网页与 iOS 会话 |
| 在安全设置中换绑验证器 | 全部网页与 iOS 会话 |
| 恢复旧快照后执行 `revoke-sessions` | 快照中的全部会话 |

修改管理员密码：用 `./mailhub hash-password` 生成新哈希，更新环境变量后重启。启动时检测到密码哈希与库内记录不一致，会自动吊销此前签发的全部会话。

**恢复旧数据库快照会让此前已失效的会话重新有效。** 恢复旧快照后、启动服务前，必须执行：

```sh
./mailhub revoke-sessions --data-dir ./restored
```

该命令需要通过环境变量提供原主密钥（以及自定义过的管理员用户名）。它只改写验证器状态中的会话纪元，不改动邮件、草稿、验证器密钥和账号凭据，也不升级数据库结构或改变日志模式，执行后快照仍可通过只读验证。

该命令只适用于停机后、没有进程访问的 **v7 及更新版本**离线快照，存在 WAL/SHM/journal 侧文件时拒绝执行。正常重启不需要运行该命令。

## SQLite 迁移与升级说明

- **Migration v10**（`v0.2.4`）：为 `messages` 新增 `text_body_derived` 标记，支持纯 HTML 邮件正文进入 FTS5 索引及 `mailhub reindex-fts` 回填。
- **Migration v11**（本版）：自动从 v10 平滑升级，幂等安全——将 `messages_fts` 重建为外置内容表（消除重复正文）、删除已退役空表（`client_grants`、`client_used_refresh`、`client_cursors`、`app_settings`）、清空 `messages.html_body`（读信时按需从不可变 `.eml` 流式解析并做受限 LRU 缓存），并为 `attachments` 增加 `content_sha256` 校验和列。

记录旧版本、启动参数和配置，保留旧二进制与完整停机备份。先用新版本在隔离恢复副本演练，核对后再切换。失败时停新服务，使用旧二进制、匹配配置与升级前完整备份恢复到另一空目录，不要用旧程序直接打开已迁移到新版本的数据库。
