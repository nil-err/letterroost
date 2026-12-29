import SwiftUI

/// Unified Security & Tokens center aligned with `AUTH_SECURITY_SPEC.md §4.1`:
/// 1) 10-minute Reauth status strip with live monospaced countdown
/// 2) Two-Factor Authentication (TOTP) status, offline QR enrollment, recovery code rotation, disable
/// 3) Active Devices & Sessions list, single kick, and revoke-all (all protected by 10m Reauth)
/// 4) API Tokens (MCP/Integration PAT) cards with legacy-format badge and 10m-Reauth revoke
@MainActor
public struct SecurityCenterView: View {
    let session: SessionCoordinator

    @State private var totpStatus: TOTPStatusDTO?
    @State private var sessions: [ActiveSessionDTO] = []
    @State private var tokens: [MCPTokenDTO] = []
    @State private var isLoading = false
    @State private var errorMessage: String?
    @State private var infoMessage: String?
    @State private var nowTick = Date()

    // TOTP modals
    @State private var enrollment: TOTPStartResponseDTO?
    @State private var enrollVerifyCode = ""
    @State private var oneTimeRecoveryCodes: [String]?
    @State private var showRegenRecoveryAlert = false
    @State private var regenTOTPCode = ""
    @State private var showDisableTOTPAlert = false
    @State private var disableCode = ""
    @State private var disableUseRecovery = false
    @State private var showRotateOldCodeAlert = false
    @State private var rotateOldCode = ""

    // Confirmations
    @State private var confirmingRevokeAll = false
    @State private var confirmingKickSession: ActiveSessionDTO?
    @State private var confirmingRevokeToken: MCPTokenDTO?

    public init(session: SessionCoordinator) {
        self.session = session
    }

    private var reauthRemainingSeconds: Int {
        guard let exp = session.session?.reauthExpiresAt else { return 0 }
        return max(0, Int(exp.timeIntervalSince(nowTick)))
    }

    public var body: some View {
        ZStack {
            DesignTokens.bgCanvas.ignoresSafeArea()
            ScrollView {
                VStack(alignment: .leading, spacing: DesignTokens.Spacing.lg) {
                    reauthStatusBanner

                    if let errorMessage, !errorMessage.isEmpty {
                        banner(text: errorMessage, icon: "exclamationmark.triangle.fill", fg: DesignTokens.danger, bg: DesignTokens.dangerSoft)
                    }
                    if let infoMessage, !infoMessage.isEmpty {
                        banner(text: infoMessage, icon: "checkmark.circle.fill", fg: DesignTokens.success, bg: DesignTokens.successSoft)
                    }

                    totpSection
                    activeSessionsSection
                    apiTokensSection
                }
                .padding(DesignTokens.Spacing.lg)
            }
        }
        .overlay(alignment: .top) { TopProgressBar(isActive: isLoading) }
        .navigationTitle("安全与令牌")
        .lrInlineNavigationTitle()
        .toolbar {
            ToolbarItem(placement: .primaryAction) {
                Button { Task { await loadAll() } } label: {
                    Image(systemName: "arrow.clockwise")
                }
                .disabled(isLoading)
            }
        }
        .task {
            await loadAll()
            while !Task.isCancelled {
                try? await Task.sleep(for: .seconds(1))
                nowTick = Date()
            }
        }
        .sheet(item: Binding(
            get: { enrollment.map { EnrollmentItem(dto: $0) } },
            set: { if $0 == nil { enrollment = nil; enrollVerifyCode = "" } }
        )) { item in
            totpEnrollSheet(item.dto)
                .lrSecurityOverlay()
                .lrReauthPresenter(
                    session: session,
                    preferences: session.preferences,
                    hostID: "security-enroll-\(item.id)"
                )
        }
        .sheet(item: Binding(
            get: { oneTimeRecoveryCodes.map { RecoveryCodesItem(codes: $0) } },
            set: { if $0 == nil { oneTimeRecoveryCodes = nil } }
        )) { item in
            recoveryCodesSheet(item.codes)
                .lrSecurityOverlay()
        }
        .alert("重新生成一次性恢复码", isPresented: $showRegenRecoveryAlert) {
            TextField("当前 6 位动态码", text: $regenTOTPCode)
            Button("取消", role: .cancel) { regenTOTPCode = "" }
            Button("重新生成") {
                let code = regenTOTPCode
                regenTOTPCode = ""
                runAction {
                    let res = try await session.regenerateRecoveryCodes(totpCode: code)
                    oneTimeRecoveryCodes = res.recoveryCodes
                    await loadAll()
                }
            }
        } message: {
            Text("原全部恢复码将立即作废，并生成 8 组新的恢复码。")
        }
        .alert("验证当前动态码以更换验证器", isPresented: $showRotateOldCodeAlert) {
            TextField("当前 6 位动态码", text: $rotateOldCode)
            Button("取消", role: .cancel) { rotateOldCode = "" }
            Button("继续") {
                let code = rotateOldCode
                rotateOldCode = ""
                runAction {
                    enrollment = try await session.startTOTPEnrollment(oldCode: code)
                }
            }
        }
        .alert("停用两步验证", isPresented: $showDisableTOTPAlert) {
            TextField(disableUseRecovery ? "恢复码 (XXXX-XXXX-XXXX)" : "6 位动态码", text: $disableCode)
            Button(disableUseRecovery ? "改用动态码" : "改用恢复码") {
                disableUseRecovery.toggle()
                disableCode = ""
                showDisableTOTPAlert = true
            }
            Button("取消", role: .cancel) { disableCode = "" }
            Button("确认停用", role: .destructive) {
                let code = disableCode
                let useRec = disableUseRecovery
                disableCode = ""
                runAction {
                    try await session.disableTOTP(
                        totpCode: useRec ? "" : code,
                        recoveryCode: useRec ? code : ""
                    )
                    infoMessage = "两步验证已停用，其他活跃会话已自动注销。"
                    await loadAll()
                }
            }
        } message: {
            Text("停用后将作废所有恢复码并注销其他全部设备。")
        }
        .confirmationDialog("退出全部活跃设备？", isPresented: $confirmingRevokeAll, titleVisibility: .visible) {
            Button("退出全部设备", role: .destructive) {
                runAction { try await session.revokeAllSessions() }
            }
            Button("取消", role: .cancel) {}
        } message: {
            Text("对象：当前账户下全部 \(sessions.count) 台活跃设备（含本机）。所有 Web Cookie 与原生令牌将立即吊销，本机只读缓存也会同步清空。")
        }
        .confirmationDialog(
            "踢出设备「\(confirmingKickSession?.deviceLabel ?? "")」？",
            isPresented: Binding(get: { confirmingKickSession != nil }, set: { if !$0 { confirmingKickSession = nil } }),
            presenting: confirmingKickSession
        ) { item in
            Button("确认踢出", role: .destructive) {
                runAction {
                    try await session.revokeSession(id: item.id, isCurrent: item.isCurrent)
                    infoMessage = "已踢出设备 \(item.deviceLabel)。"
                    await loadAll()
                }
            }
            Button("取消", role: .cancel) {}
        } message: { item in
            Text("对象：\(item.deviceLabel)（\(item.platform)）。该设备将立即失效，需重新登录。")
        }
        .confirmationDialog(
            "吊销 API 令牌「\(confirmingRevokeToken?.name ?? "")」？",
            isPresented: Binding(get: { confirmingRevokeToken != nil }, set: { if !$0 { confirmingRevokeToken = nil } }),
            presenting: confirmingRevokeToken
        ) { tok in
            Button("确认吊销", role: .destructive) {
                runAction {
                    try await session.revokeMCPToken(id: tok.id)
                    infoMessage = "已吊销令牌 \(tok.name)。"
                    await loadAll()
                }
            }
            Button("取消", role: .cancel) {}
        } message: { tok in
            Text("对象：\(tok.name)（\(tok.tokenPrefix)…）。使用此令牌的 MCP / 自动化集成将立即失去访问权限，且不可撤销。")
        }
    }

    private var reauthStatusBanner: some View {
        HStack(spacing: DesignTokens.Spacing.sm) {
            if reauthRemainingSeconds > 0 {
                Image(systemName: "checkmark.shield.fill")
                    .foregroundStyle(DesignTokens.success)
                Text("安全复验有效 · 剩余 \(MailDateFormatting.countdownMMSS(seconds: reauthRemainingSeconds))")
                    .font(.footnote.weight(.medium))
                    .foregroundStyle(DesignTokens.success)
                    .monospacedDigit()
            } else {
                Image(systemName: "lock.shield")
                    .foregroundStyle(DesignTokens.textSecondary)
                Text("修改两步验证、踢出设备或吊销令牌时需验证当前密码（10 分钟有效）")
                    .font(.footnote)
                    .foregroundStyle(DesignTokens.textSecondary)
            }
            Spacer(minLength: 0)
        }
        .padding(DesignTokens.Spacing.md)
        .background(
            reauthRemainingSeconds > 0 ? DesignTokens.successSoft : DesignTokens.bgSubtle,
            in: RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous)
        )
    }

    private var totpSection: some View {
        VStack(alignment: .leading, spacing: DesignTokens.Spacing.md) {
            Text("登录与两步验证（TOTP）")
                .font(.subheadline.weight(.semibold))
                .foregroundStyle(DesignTokens.textPrimary)

            VStack(alignment: .leading, spacing: DesignTokens.Spacing.md) {
                HStack {
                    VStack(alignment: .leading, spacing: 3) {
                        Text("账户：\(session.session?.username ?? "-")")
                            .font(.subheadline.weight(.medium))
                            .foregroundStyle(DesignTokens.textPrimary)
                        Text("密码由服务端环境变量管理")
                            .font(.caption)
                            .foregroundStyle(DesignTokens.textTertiary)
                    }
                    Spacer()
                    let enabled = totpStatus?.enabled ?? session.session?.totpEnabled ?? false
                    Text(enabled ? "已启用 2FA" : "未启用")
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(enabled ? DesignTokens.success : DesignTokens.textSecondary)
                        .padding(.horizontal, 8)
                        .padding(.vertical, 3)
                        .background(enabled ? DesignTokens.successSoft : DesignTokens.bgSubtle, in: Capsule())
                }

                Divider()

                if totpStatus?.enabled == true {
                    let rem = totpStatus?.remainingRecoveryCodes ?? 0
                    HStack {
                        Label(
                            "剩余一次性恢复码：\(rem) 组",
                            systemImage: rem <= 2 ? "exclamationmark.triangle.fill" : "key.fill"
                        )
                        .font(.footnote)
                        .foregroundStyle(rem <= 2 ? DesignTokens.warning : DesignTokens.textSecondary)
                        .monospacedDigit()
                        Spacer()
                        if let confirmed = RFC3339Date.parse(totpStatus?.confirmedAt) {
                            Text("启用于 \(MailDateFormatting.shortMonthDay(confirmed))")
                                .font(.caption)
                                .foregroundStyle(DesignTokens.textTertiary)
                                .monospacedDigit()
                        }
                    }

                    HStack(spacing: DesignTokens.Spacing.sm) {
                        Button("重置恢复码") {
                            regenTOTPCode = ""
                            showRegenRecoveryAlert = true
                        }
                        .buttonStyle(.bordered)
                        .controlSize(.small)

                        Button("更换验证器") {
                            rotateOldCode = ""
                            showRotateOldCodeAlert = true
                        }
                        .buttonStyle(.bordered)
                        .controlSize(.small)

                        Spacer()

                        Button("停用", role: .destructive) {
                            disableUseRecovery = false
                            disableCode = ""
                            showDisableTOTPAlert = true
                        }
                        .buttonStyle(.bordered)
                        .controlSize(.small)
                    }
                } else {
                    Text("启用基于 RFC 6238 的 6 位动态码验证器，并获赠 8 组一次性恢复码。")
                        .font(.footnote)
                        .foregroundStyle(DesignTokens.textSecondary)
                    Button {
                        runAction {
                            enrollment = try await session.startTOTPEnrollment()
                        }
                    } label: {
                        Text("启用两步验证")
                            .font(.footnote.weight(.semibold))
                            .foregroundStyle(DesignTokens.textOnFill)
                            .padding(.horizontal, 14)
                            .padding(.vertical, 8)
                            .background(
                                DesignTokens.brandFill,
                                in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                            )
                    }
                    .buttonStyle(.plain)
                }
            }
            .padding(DesignTokens.Spacing.md)
            .lrCardChrome()
        }
    }

    private var activeSessionsSection: some View {
        VStack(alignment: .leading, spacing: DesignTokens.Spacing.md) {
            HStack {
                Text("活跃设备与会话 · \(sessions.count)")
                    .font(.subheadline.weight(.semibold))
                    .foregroundStyle(DesignTokens.textPrimary)
                    .monospacedDigit()
                Spacer()
                if !sessions.isEmpty {
                    Button("退出全部设备", role: .destructive) {
                        confirmingRevokeAll = true
                    }
                    .font(.caption.weight(.semibold))
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                }
            }

            VStack(spacing: 0) {
                if sessions.isEmpty {
                    Text("暂无活跃设备记录")
                        .font(.footnote)
                        .foregroundStyle(DesignTokens.textSecondary)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(DesignTokens.Spacing.md)
                } else {
                    ForEach(Array(sessions.enumerated()), id: \.element.id) { index, item in
                        HStack(alignment: .top, spacing: DesignTokens.Spacing.md) {
                            Image(systemName: platformIcon(item.platform))
                                .font(.title3)
                                .foregroundStyle(item.isCurrent ? DesignTokens.brand : DesignTokens.textSecondary)
                                .frame(width: 28)

                            VStack(alignment: .leading, spacing: 3) {
                                HStack(spacing: 6) {
                                    Text(item.deviceLabel.isEmpty ? item.platform : item.deviceLabel)
                                        .font(.subheadline.weight(.medium))
                                        .foregroundStyle(DesignTokens.textPrimary)
                                    if item.isCurrent {
                                        Text("当前设备")
                                            .font(.caption2.weight(.semibold))
                                            .foregroundStyle(DesignTokens.brand)
                                            .padding(.horizontal, 6)
                                            .padding(.vertical, 2)
                                            .background(DesignTokens.brandSoft, in: Capsule())
                                    }
                                }
                                Text(sessionSubtitle(item))
                                    .font(.caption)
                                    .foregroundStyle(DesignTokens.textSecondary)
                                    .monospacedDigit()
                            }

                            Spacer(minLength: 4)

                            if !item.isCurrent {
                                Button("踢出", role: .destructive) {
                                    confirmingKickSession = item
                                }
                                .font(.caption.weight(.medium))
                                .buttonStyle(.bordered)
                                .controlSize(.small)
                            }
                        }
                        .padding(DesignTokens.Spacing.md)
                        if index < sessions.count - 1 {
                            Divider()
                        }
                    }
                }
            }
            .lrCardChrome()
        }
    }

    private var apiTokensSection: some View {
        VStack(alignment: .leading, spacing: DesignTokens.Spacing.md) {
            HStack {
                Text("API 令牌与 MCP 集成 · \(tokens.count)")
                    .font(.subheadline.weight(.semibold))
                    .foregroundStyle(DesignTokens.textPrimary)
                    .monospacedDigit()
                Spacer()
            }

            HStack(spacing: 6) {
                Image(systemName: "shield.checkerboard")
                    .foregroundStyle(DesignTokens.info)
                Text("安全红线：工作邮箱严禁通过 MCP / PAT 直发，须在 Web 或本客户端人工审阅发送。")
                    .font(.caption)
                    .foregroundStyle(DesignTokens.textSecondary)
            }
            .padding(DesignTokens.Spacing.sm)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(
                DesignTokens.infoSoft,
                in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
            )

            VStack(spacing: 0) {
                if tokens.isEmpty {
                    Text("尚未创建 API 令牌（可在完整网页版中创建并配置最小 Scope）")
                        .font(.footnote)
                        .foregroundStyle(DesignTokens.textSecondary)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(DesignTokens.Spacing.md)
                } else {
                    ForEach(Array(tokens.enumerated()), id: \.element.id) { index, tok in
                        VStack(alignment: .leading, spacing: 6) {
                            HStack(spacing: 6) {
                                Text(tok.name)
                                    .font(.subheadline.weight(.semibold))
                                    .foregroundStyle(DesignTokens.textPrimary)
                                tokenStatusBadge(tok.status)
                                if tok.legacyFormat == true {
                                    Text("旧前缀兼容")
                                        .font(.caption2.weight(.medium))
                                        .foregroundStyle(DesignTokens.warning)
                                        .padding(.horizontal, 6)
                                        .padding(.vertical, 2)
                                        .background(DesignTokens.warningSoft, in: Capsule())
                                }
                                Spacer()
                                if tok.status == "active" {
                                    Button("吊销", role: .destructive) {
                                        confirmingRevokeToken = tok
                                    }
                                    .font(.caption.weight(.medium))
                                    .buttonStyle(.bordered)
                                    .controlSize(.small)
                                }
                            }

                            HStack(spacing: 6) {
                                Text("\(tok.tokenPrefix)…")
                                    .font(.caption.monospaced())
                                    .foregroundStyle(DesignTokens.textSecondary)
                                ForEach(tok.scopes, id: \.self) { scope in
                                    Text(scope)
                                        .font(.caption2.weight(.medium))
                                        .foregroundStyle(DesignTokens.brand)
                                        .padding(.horizontal, 6)
                                        .padding(.vertical, 2)
                                        .background(DesignTokens.brandSoft, in: Capsule())
                                }
                            }

                            Text(tokenMetaLine(tok))
                                .font(.caption2)
                                .foregroundStyle(DesignTokens.textTertiary)
                                .monospacedDigit()
                        }
                        .padding(DesignTokens.Spacing.md)
                        if index < tokens.count - 1 {
                            Divider()
                        }
                    }
                }
            }
            .lrCardChrome()
        }
    }

    private func totpEnrollSheet(_ dto: TOTPStartResponseDTO) -> some View {
        NavigationStack {
            ZStack {
                DesignTokens.bgCanvas.ignoresSafeArea()
                ScrollView {
                    VStack(spacing: DesignTokens.Spacing.lg) {
                        Text("请使用验证器 App 扫描下方二维码或手动输入密钥")
                            .font(.subheadline)
                            .foregroundStyle(DesignTokens.textSecondary)
                            .multilineTextAlignment(.center)

                        if let qrImage = LocalQRCodeRenderer.swiftUIImage(for: dto.otpauthUri) {
                            qrImage
                                .interpolation(.none)
                                .resizable()
                                .scaledToFit()
                                .frame(width: 196, height: 196)
                                .padding(14)
                                .background(
                                    Color.white,
                                    in: RoundedRectangle(cornerRadius: DesignTokens.Radius.card, style: .continuous)
                                )
                        }

                        HStack {
                            Text(dto.secretBase32)
                                .font(.caption.monospaced())
                                .foregroundStyle(DesignTokens.textPrimary)
                                .textSelection(.enabled)
                            Spacer()
                            Button("复制密钥") {
                                PlatformClipboard.copy(dto.secretBase32)
                            }
                            .buttonStyle(.bordered)
                            .controlSize(.small)
                        }
                        .padding(DesignTokens.Spacing.md)
                        .lrCardChrome()

                        VStack(alignment: .leading, spacing: 6) {
                            Text("输入验证器生成的 6 位动态码")
                                .font(.footnote.weight(.semibold))
                                .foregroundStyle(DesignTokens.textSecondary)
                            TextField("123456", text: $enrollVerifyCode)
                                .textFieldStyle(.plain)
                                .font(.title3.monospacedDigit())
                                .lrNumberKeyboard()
                                .lrInputChrome()
                        }

                        Button {
                            let code = enrollVerifyCode
                            runAction {
                                let res = try await session.confirmTOTPEnrollment(
                                    enrollmentId: dto.enrollmentId,
                                    totpCode: code
                                )
                                enrollment = nil
                                enrollVerifyCode = ""
                                oneTimeRecoveryCodes = res.recoveryCodes
                                await loadAll()
                            }
                        } label: {
                            Text("确认激活两步验证")
                                .font(.subheadline.weight(.semibold))
                                .foregroundStyle(DesignTokens.textOnFill)
                                .frame(maxWidth: .infinity, minHeight: 42)
                                .background(
                                    DesignTokens.brandFill,
                                    in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                                )
                        }
                        .buttonStyle(.plain)
                        .disabled(enrollVerifyCode.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                    }
                    .padding(DesignTokens.Spacing.xl)
                }
            }
            .navigationTitle("绑定两步验证")
            .lrInlineNavigationTitle()
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("取消") { enrollment = nil }
                }
            }
        }
        #if os(macOS)
        .frame(minWidth: 420, minHeight: 520)
        #endif
    }

    private func recoveryCodesSheet(_ codes: [String]) -> some View {
        NavigationStack {
            ZStack {
                DesignTokens.bgCanvas.ignoresSafeArea()
                VStack(alignment: .leading, spacing: DesignTokens.Spacing.lg) {
                    banner(
                        text: "恢复码仅在此处显示一次，关闭后无法再次查看。每组仅可使用一次，请妥善离线保存。",
                        icon: "exclamationmark.triangle.fill",
                        fg: DesignTokens.warning,
                        bg: DesignTokens.warningSoft
                    )

                    LazyVGrid(columns: [GridItem(.flexible()), GridItem(.flexible())], spacing: 10) {
                        ForEach(codes, id: \.self) { code in
                            Text(code)
                                .font(.callout.monospaced().weight(.semibold))
                                .foregroundStyle(DesignTokens.textPrimary)
                                .padding(.vertical, 8)
                                .frame(maxWidth: .infinity)
                                .background(
                                    DesignTokens.bgSurface,
                                    in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                                )
                                .overlay(
                                    RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                                        .stroke(DesignTokens.borderSubtle, lineWidth: 1)
                                )
                                .textSelection(.enabled)
                        }
                    }

                    HStack(spacing: DesignTokens.Spacing.md) {
                        Button {
                            PlatformClipboard.copy(codes.joined(separator: "\n"))
                            infoMessage = "已复制全部 8 组恢复码。"
                        } label: {
                            Label("全部复制", systemImage: "doc.on.doc")
                                .frame(maxWidth: .infinity, minHeight: 38)
                        }
                        .buttonStyle(.bordered)

                        Button {
                            oneTimeRecoveryCodes = nil
                        } label: {
                            Text("我已妥善保存")
                                .fontWeight(.semibold)
                                .foregroundStyle(DesignTokens.textOnFill)
                                .frame(maxWidth: .infinity, minHeight: 38)
                                .background(
                                    DesignTokens.brandFill,
                                    in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                                )
                        }
                        .buttonStyle(.plain)
                    }
                    Spacer()
                }
                .padding(DesignTokens.Spacing.xl)
            }
            .navigationTitle("一次性恢复码")
            .lrInlineNavigationTitle()
        }
        #if os(macOS)
        .frame(minWidth: 440, minHeight: 400)
        #endif
    }

    private func banner(text: String, icon: String, fg: Color, bg: Color) -> some View {
        HStack(alignment: .top, spacing: DesignTokens.Spacing.sm) {
            Image(systemName: icon).foregroundStyle(fg)
            Text(text).font(.footnote).foregroundStyle(fg)
            Spacer(minLength: 0)
        }
        .padding(DesignTokens.Spacing.md)
        .background(bg, in: RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous))
    }

    private func tokenStatusBadge(_ status: String) -> some View {
        let (label, fg, bg): (String, Color, Color) = {
            switch status.lowercased() {
            case "active": return ("有效", DesignTokens.success, DesignTokens.successSoft)
            case "expired": return ("已过期", DesignTokens.textSecondary, DesignTokens.bgSubtle)
            default: return ("已吊销", DesignTokens.danger, DesignTokens.dangerSoft)
            }
        }()
        return Text(label)
            .font(.caption2.weight(.semibold))
            .foregroundStyle(fg)
            .padding(.horizontal, 6)
            .padding(.vertical, 2)
            .background(bg, in: Capsule())
    }

    private func platformIcon(_ platform: String) -> String {
        switch platform.lowercased() {
        case "ios": return "iphone"
        case "macos": return "laptopcomputer"
        default: return "globe"
        }
    }

    private func sessionSubtitle(_ item: ActiveSessionDTO) -> String {
        var parts: [String] = []
        if let seen = RFC3339Date.parse(item.lastSeenAt) {
            parts.append("活跃 \(MailDateFormatting.listDate(seen))")
        }
        if let created = RFC3339Date.parse(item.createdAt) {
            parts.append("登录 \(MailDateFormatting.shortMonthDay(created))")
        }
        if let exp = RFC3339Date.parse(item.expiresAt) {
            parts.append("过期 \(MailDateFormatting.shortMonthDay(exp))")
        }
        if let abs = RFC3339Date.parse(item.absoluteExpiresAt) {
            parts.append("上限 \(MailDateFormatting.shortMonthDay(abs))")
        }
        return parts.joined(separator: " · ")
    }

    private func tokenMetaLine(_ tok: MCPTokenDTO) -> String {
        var parts: [String] = []
        if let created = RFC3339Date.parse(tok.createdAt) {
            parts.append("创建 \(MailDateFormatting.shortMonthDay(created))")
        }
        if let used = RFC3339Date.parse(tok.lastUsedAt) {
            parts.append("最近使用 \(MailDateFormatting.listDate(used))")
        } else {
            parts.append("未使用")
        }
        if let exp = RFC3339Date.parse(tok.expiresAt) {
            parts.append("到期 \(MailDateFormatting.shortMonthDay(exp))")
        } else {
            parts.append("永不过期")
        }
        return parts.joined(separator: " · ")
    }

    private func loadAll() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            _ = try? await session.refreshProfile()
            async let totp = session.getTOTPStatus()
            async let sess = session.listActiveSessions()
            async let toks = session.listMCPTokens()
            totpStatus = try await totp
            sessions = try await sess
            tokens = try await toks.tokens
        } catch let apiError as APIError where apiError == .cancelled {
            return
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    private func runAction(_ block: @escaping @MainActor () async throws -> Void) {
        errorMessage = nil
        infoMessage = nil
        Task {
            do {
                try await block()
            } catch let apiError as APIError where apiError == .cancelled {
                return
            } catch {
                errorMessage = error.localizedDescription
            }
        }
    }
}

private struct EnrollmentItem: Identifiable {
    let dto: TOTPStartResponseDTO
    var id: String { dto.enrollmentId }
}

private struct RecoveryCodesItem: Identifiable {
    let id = UUID()
    let codes: [String]
}
