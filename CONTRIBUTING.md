# 贡献指南

请先说明预期行为、复现步骤和受影响的版本。用独立分支提交最小变更并补回归测试。只用合成账号、保留示例域和回环服务，禁止引入真实邮件、凭据、运行目录或部署配置。安全问题按 [SECURITY.md](SECURITY.md) 私下处理。

按 [README](README.md) 构建 Web 后，在根目录执行以下检查。共享机器串行跑竞态测试。

```sh
go vet ./...
go test -p 1 -race -count=1 ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false -o /dev/null ./cmd/mailhub
```

归档与数据库提交完成后才能处理远端移除，移除前重验原件大小和 SHA-256。禁止全箱清除、通过目录操作删除归档原件或绕过工作账号发送限制。实验接口测试见[本地联调说明](internal/clientapi/README.md)。

变更依赖时更新锁文件、来源和声明，并核对实际构建物。请在评审中注明验证范围、未验证项和兼容影响。自有服务端和 Web 采用 AGPL-3.0-only。请确认你有权按此许可贡献，保留第三方署名与许可。增删源码文件时同步更新 SOURCE_FILES，重建并核对下载包。
