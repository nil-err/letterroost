# LetterRoost 信巢 · iOS 0.2.2 (5)

主客户端连接普通 `mailhub serve` 实例，与 Web 使用同一站点的登录页和 `/api/` 接口。无需启动独立的实验服务，也无需填写邮箱或供应商密码。

## 连接

从 `0.2.1 (4)` 升级后，请重新填写服务器地址并登录一次。新版本按应用标识存取钥匙串会话。

1. 确认同一版本的服务端和 Web 已一起构建，手机能通过受信任的 HTTPS 地址打开该站点。
2. 输入站点基址，例如 `https://mail.example.org/`，选择「继续网页登录」。若站点挂在路径前缀下，请保留该前缀。仅在确认域名后，在系统网页中完成登录和站点要求的二次验证。
3. 返回应用后即可使用该站点的邮箱。会话到期后重新登录。此会话具有普通 Web 账号的权限，发送邮件等操作可能影响真实邮箱。

登录从同站的 `/api/mobile/authorize` 开始。应用核对回调状态，用一次性授权码和 PKCE 校验值请求 `/api/mobile/exchange`，将返回的会话 Cookie 存入本机钥匙串。邮件、目录、草稿等请求均访问同一站点。如果登录失败，先检查站点基址、HTTPS、代理保留的主机名与路径前缀，以及服务端和 Web 是否配套。

应用使用的全部接口见[主客户端接口文档](../docs/mobile-api.md)，与网页端共用同一套 `/api/` 接口。

## 构建

在 macOS 安装 Xcode 和 XcodeGen，在仓库的 `ios/` 目录执行以下命令。项目面向 iOS 17 及以上的 iPhone，默认关闭签名并使用示例应用标识。

```sh
xcodegen generate --spec project.yml
xcodebuild -project LetterRoost.xcodeproj -scheme LetterRoost \
  -destination 'generic/platform=iOS Simulator' CODE_SIGNING_ALLOWED=NO build
```

[project.yml](project.yml) 只将 [App/](App/) 纳入主应用。SwiftPM 测试和 [回环原型](Mock.md) 针对旧实验代码，不能验证主应用的登录、收发或界面。

## 历史存档

保留 [旧客户端说明](Experimental.md)、[协议草案](../protocol/README.zh-CN.md)、[实验接口](../internal/clientapi/README.md)及对应的 Core、MockApp、Stub、Tests 和 Integration 文件，供查阅和复现旧实验。其中[协议草案](../protocol/README.zh-CN.md)描述的是旧版 `/api/v1/` 接口，仅作历史归档，主客户端不使用。主客户端无需启用 `--client-lab` 或 `--client-personal`，不使用旧版 `/api/v1/` 登录流程。
