# LetterRoost（信巢）

根目录包含服务端和 Web，[iOS 客户端](ios/README.md)采用 [MIT 许可](ios/LICENSE)。请在各自子目录运行对应的构建和检查命令。

LetterRoost 是单用户自托管邮件归档与安全工作台。你可以在 Web 或 iOS 中接入多个邮箱、全文检索本地归档、按文件夹整理邮件、通过事件推送（Webhook）与只读集成接口联动外部记账/时间线服务，并审阅确认发送草稿。原信以不可变 `.eml` 文件保存，移除文件夹副本不影响本地归档原件。

服务端与 Web 仓库为 `nil-err/letterroost`，Go 模块为 `github.com/nil-err/letterroost`。支持 `LETTERROOST_*` 环境变量并自动向后兼容 `MAILHUB_*`；为兼容已有实例，命令名 `mailhub`、数据库文件名 `mailhub.sqlite`、MCP 服务标识与 `X-MailHub-*` Webhook 签名头保持不变。请保留原有主密钥和数据目录。

最新版本与变更见[版本记录](CHANGELOG.md)和 [GitHub Releases](https://github.com/nil-err/letterroost/releases)。历史 `/api/v1/` 实验协议与试验客户端已归档在 Git tag `archive/client-v1-experiment`，不再随主分支维护。

请先阅读[安装、备份与升级](INSTALL.md)、[安全说明](SECURITY.md)和[贡献指南](CONTRIBUTING.md)。

## 快速部署（Docker Compose）

仓库提供开箱即用的 [docker-compose.example.yml](docker-compose.example.yml) 与 [.env.example](.env.example)：

```sh
cp .env.example .env
cp docker-compose.example.yml docker-compose.yml
# 填写 LETTERROOST_MASTER_KEY 与 LETTERROOST_ADMIN_PASSWORD_HASH 后启动
docker compose up -d
```

详见[安装、备份与升级](INSTALL.md)。

## iOS 主客户端

[信巢 iOS](ios/README.md) 直接连接普通 `mailhub serve` 实例。输入 Web 站点的 HTTPS 基址，在系统网页完成同站登录。应用通过 `/api/mobile/authorize` 和 `/api/mobile/exchange` 建立会话，之后与 Web 共用同站 `/api/` 接口。请配套构建服务端和 Web。

这些接口的请求、响应与状态码见[主客户端接口文档](docs/mobile-api.md)，包括登录与移动端换码、账号、连接测试、邮件、文件夹、分拣规则、草稿、附件 `If-Match` 校验、只读集成接口以及发送流程。

## 构建与检查

使用 Go 1.24 或更新版本、Node.js 24 和 Python 3.11 以上版本。在项目根目录执行以下命令。Go 会在编译时嵌入 Web 构建产物。

```sh
(cd web && npm ci --ignore-scripts && npm test && npm run lint && npm run build)
go vet ./...
go test -p 1 -race -count=1 ./cmd/... ./internal/... ./web
CGO_ENABLED=0 go build -trimpath -buildvcs=false -o mailhub ./cmd/mailhub
./mailhub help
```

## 在本机试用

首次试用请使用独立空目录。运行 `./mailhub hash-password` 生成管理员密码哈希。通过私有运行环境提供 `LETTERROOST_ADMIN_PASSWORD_HASH`（或 `MAILHUB_ADMIN_PASSWORD_HASH`）和 `LETTERROOST_MASTER_KEY`（或 `MAILHUB_MASTER_KEY`），后者使用 32 个随机字节的 Base64 编码。凭据和备份均需单独保护。

```sh
./mailhub serve --listen 127.0.0.1:8080 --data-dir ./trial-data --disable-sync
```

在浏览器打开 `http://127.0.0.1:8080/`。该命令停用后台 IMAP 同步。工作邮箱请明确选择工作级别，AI（MCP）无法直接发送工作邮件，须在 Web 或 iOS 审阅后手动发送。事件推送（Webhook）默认排除工作邮箱，且仅推送元数据模式绝不泄露正文与附件名。自定义发件别名需显式启用并填写允许域名。

## 从 Thunderbird 导入

先备份源目录，在仓外私有工作目录用独立数据目录预检。下例将 `Example.sbd` 下的邮件归到 `Archive`，将 `Receipts` 中未找到相同原件的邮件也归到该账号。

```sh
./mailhub import-mbox --source ./LocalFolders --data-dir ./trial-data \
  --account-root Example=Archive --folder-owner Receipts=Archive --dry-run \
  --report-json ./preview.json --report-md ./preview.md
```

核对目录、账号和计数后，更换报告文件名并去掉 `--dry-run` 执行。重复传入映射可添加更多目录，顶层目录按去掉 `.sbd` 的名称精确匹配。`--legacy-root` 指定旧临时归档根目录，下一层按账号映射处理。只有处理目录时显式使用 `--collections-only`。

已有同名账号保留配置。新导入账号默认按工作级别离线保存，不自动连接供应商或允许别名。未匹配原件且无映射的邮件归入 `Uncategorized`，请先确认归属。迁移报告可能包含路径和邮件信息，请仅在本地查看。

## 许可与对应源码

本仓库自有服务端和 Web 按 GNU Affero General Public License 第 3 版授权（SPDX `AGPL-3.0-only`），不包含后续版本。完整条款、免责声明和责任限制见 [LICENSE](LICENSE)。第三方组件沿用各自许可，详见 [Go 声明](GO-NOTICES.txt)、[Web 声明](web/public/WEB-NOTICES.txt)及[来源说明](THIRD_PARTY.md)。

从登录页或工作台顶部选择「源码」，也可以直接在服务基址下获取 `source.tar.gz`。默认本机地址为 `http://127.0.0.1:8080/source.tar.gz`。该压缩包包含本次构建使用的项目源码、测试、依赖清单、构建脚本及安装文档。解包后按[安装指南](INSTALL.md)构建。运行修改版时请向远程交互用户提供实际运行版本的对应源码，保留显著、免费且可用的下载入口。请查阅许可第 13 条及其他适用条款。
