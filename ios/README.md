# LetterRoost（信巢）· iOS 0.2.5 (6)

主客户端直接连接普通 `mailhub serve` 实例，与 Web 使用同一站点的登录页和 `/api/` 接口，无需填写邮箱或供应商密码。

## 连接

从 `0.2.1 (4)` 升级后，请重新填写服务器地址并登录一次。应用按 Bundle Identifier 存取钥匙串会话。

1. 确认同一版本的服务端和 Web 已一起构建，手机能通过受信任的 HTTPS 地址打开该站点。
2. 输入站点基址，例如 `https://mail.example.org/`，选择「继续网页登录」。若站点挂在路径前缀下，请保留该前缀。仅在确认域名后，在系统网页中完成登录和站点要求的二次验证。
3. 返回应用后即可使用该站点的邮箱。会话到期后重新登录。此会话具有普通 Web 账号的权限，发送邮件等操作可能影响真实邮箱。

登录从同站的 `/api/mobile/authorize` 开始。应用核对回调状态，用一次性授权码和 PKCE 校验值请求 `/api/mobile/exchange`，将返回的会话 Cookie 存入本机钥匙串。邮件、文件夹、草稿等请求均访问同一站点。

应用使用的全部接口见[主客户端接口文档](../docs/mobile-api.md)，与网页端共用同一套 `/api/` 接口。

## 构建

在 macOS 安装 Xcode 和 XcodeGen，在仓库的 `ios/` 目录执行以下命令。项目面向 iOS 17 及以上的 iPhone，默认关闭签名并使用示例应用标识。

```sh
xcodegen generate --spec project.yml
xcodebuild -project LetterRoost.xcodeproj -scheme LetterRoost \
  -destination 'generic/platform=iOS Simulator' CODE_SIGNING_ALLOWED=NO build
```

[project.yml](project.yml) 将 [App/](App/) 纳入主应用。历史 `/api/v1/` 实验客户端代码已归档至 Git tag `archive/client-v1-experiment`，主分支仅维护本目录主应用。
