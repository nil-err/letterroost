# 第三方来源与适用范围

这些材料记录依赖及随附声明。项目自有服务端和 Web 的 [AGPL-3.0-only](LICENSE) 不改变第三方组件的许可。

## 服务端

[Go 声明](GO-NOTICES.txt) 记录 Go 1.27.3 的 LICENSE、PATENTS 和 [go.mod](go.mod) 中 11 个直接、11 个间接依赖的根目录许可及附加声明，包括 modernc.org/libc 的第三方说明。版本校验值见 [go.sum](go.sum)。使用其他工具链或平台时，请用 `go version -m ./mailhub` 核对构建记录，并检查该版本额外引入的源文件、嵌套组件和数据表。

客户端配对页用 rsc.io/qr v0.2.0 生成二维码。模块 LICENSE 署名 Copyright (c) 2009 The Go Authors. All rights reserved. 完整条款见 Go 声明的 rsc.io/qr 段。若另行提供模块源码，请保留各文件自身的版权头。

## Web

[Web 声明](web/public/WEB-NOTICES.txt) 包含 React、React DOM、Scheduler、DOMPurify、Trusted Types 类型定义、Tailwind CSS 和 Vite 核心的声明。DOMPurify 包提供 Apache-2.0 和 MPL-2.0 两份文本。确切版本、来源地址与校验值见 [npm 锁文件](web/package-lock.json)。此处未覆盖独立分发开发工具和所有平台包的情况。

界面图标由 [SVG 组件](web/src/icons.tsx) 绘制，字体使用本机字体栈。

## 随附材料

分发服务端时请随附 LICENSE、GO-NOTICES.txt、WEB-NOTICES.txt 和对应源码包。Web 声明也随静态资源嵌入。变更依赖、源码或交付形式时请重新核对声明和分发条件。
