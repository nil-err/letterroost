# LetterRoost（信巢）· Apple 多端原生客户端（iOS 17+ & macOS 14+）

统一 SwiftUI 多端工程，支持 iOS 17.0+（iPhone / iPad）与 macOS 14.0+（三栏桌面端 + 完整快捷键），直接连接普通 `mailhub serve`（v12+）实例，采用 [MIT 许可](LICENSE)。

## 核心特性

- **原生直登与会话安全**：账号密码 + 自适应 TOTP / 恢复码直登 `POST /api/mobile/auth/login`，签发 `lr_app_` 独立 Bearer 令牌（30 天滑动 / 90 天绝对上限，7 天前台静默轮换），存入本机 Keychain（`<bundleId>.native-session`，`AfterFirstUnlockThisDeviceOnly`，无 App Group，强绑定规范化 `serverOrigin`）。
- **401 语义分离与代次隔离**：严格按 `(origin, subjectId, sessionGen)` 隔离请求与缓存；`401 totp_required` / `totp_invalid` 仅在登录页处理，`403 reauth_required` 弹出 10 分钟复验 Sheet 后自动重放敏感操作，网络异常保留只读轻快照，仅当前代次 `session_expired` 触发登出与原子清理。
- **三态柔和炭黑设计系统**：直接消费仓库 `design-tokens/dist/{DesignTokens.swift,Colors.xcassets}`，支持「跟随系统 / 浅色 / 深色（柔和炭黑 `#14161A`/`#1C1F25`/`#242830`）」，HTML 邮件与富文本草稿固定于独立浅色阅读纸卡片内渲染。
- **秒开缓存与丝滑浏览**：冷启秒读 `(origin, subjectId, sessionId)` 隔离轻快照（工作邮箱禁存摘要、正文/草稿/附件绝不落盘），顶栏 `2pt` 细进度条无闪烁刷新、滚动自动无限分页、乐观静默标已读、`lr-inline://` 内联图零闪跳渲染、QuickLook 附件预览与离开即清临时目录。
- **写信与本机安全**：收件人芯片流输入与本机历史联系人自动补全，完整保留工作邮箱外发警示、发前双重实时敏感度核验、`If-Match`、`expected_content_digest` 与固定 `idempotency_key`；内置可选 Face ID / Touch ID 应用锁、仅后台隐私遮罩与统一安全中心（TOTP / 恢复码 / 活跃设备管理 / API 令牌）。

## 构建与测试

在 macOS 安装 Xcode 与 XcodeGen 后，于本目录执行：

```sh
xcodegen generate --spec project.yml

# 无签名编译 iOS Target
xcodebuild -project LetterRoost.xcodeproj -scheme LetterRoost \
  -destination 'generic/platform=iOS' CODE_SIGNING_ALLOWED=NO build

# 无签名编译 macOS Target
xcodebuild -project LetterRoost.xcodeproj -scheme LetterRoostMac \
  -destination 'platform=macOS' CODE_SIGNING_ALLOWED=NO build

# 运行纯逻辑单元测试
xcodebuild -project LetterRoost.xcodeproj -scheme LetterRoostCoreTests \
  -destination 'platform=macOS' CODE_SIGNING_ALLOWED=NO test
```

公开仓默认使用占位 Bundle ID `org.example.letterroost` 且关闭签名；私有签名打包时通过 `xcodebuild` 命令行参数或仓外 `.xcconfig` 外部覆盖 `PRODUCT_BUNDLE_IDENTIFIER`、`DEVELOPMENT_TEAM` 与 `CODE_SIGNING_ALLOWED=YES`。
