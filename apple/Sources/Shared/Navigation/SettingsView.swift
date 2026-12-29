import SwiftUI

/// Cross-platform settings view (iOS Sheet & macOS native Settings Scene `⌘,`).
@MainActor
public struct SettingsView: View {
    let store: MailStore
    @Bindable var preferences: AppPreferences
    let onOpenFullWeb: (() -> Void)?

    @Environment(\.dismiss) private var dismiss
    @Environment(\.openURL) private var openURL
    @State private var cacheBytes: Int64 = 0
    @State private var contactCount: Int = 0
    @State private var isSyncingAccountID: String?
    @State private var confirmClearCache = false
    @State private var confirmLogout = false
    @State private var notice: String?
    @State private var showFullWebSheet = false
    @State private var reauthHostID = "settings-\(UUID().uuidString)"

    public init(store: MailStore, preferences: AppPreferences, onOpenFullWeb: (() -> Void)? = nil) {
        self.store = store
        self.preferences = preferences
        self.onOpenFullWeb = onOpenFullWeb
    }

    public var body: some View {
        NavigationStack {
            Form {
                appearanceAndDisplaySection
                localPrivacySection
                securityCenterSection
                connectionAndAccountsSection
                localStorageSection
                advancedSection
                logoutSection
            }
            .scrollContentBackground(.hidden)
            .background(DesignTokens.bgCanvas)
            .navigationTitle("设置")
            .lrInlineNavigationTitle()
            #if os(iOS)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) {
                    Button("完成") { dismiss() }
                }
            }
            #endif
            .task { await refreshStorageStats() }
            .sheet(isPresented: $showFullWebSheet, onDismiss: { Task { await store.refresh() } }) {
                FullWebView(session: store.session)
                    .lrSecurityOverlay()
            }
            .confirmationDialog("清空本地缓存与联系人索引？", isPresented: $confirmClearCache, titleVisibility: .visible) {
                Button("立即清空", role: .destructive) {
                    Task {
                        await store.session.clearLocalCaches()
                        await refreshStorageStats()
                        notice = "已清空本机只读快照缓存、联系人索引与临时预览文件。"
                    }
                }
                Button("取消", role: .cancel) {}
            } message: {
                Text("将清除本地列表快照缓存（\(ByteCountFormatter.string(fromByteCount: cacheBytes, countStyle: .file))）与 \(contactCount) 条自动补全联系人，不影响服务端邮件原件。")
            }
            .confirmationDialog("退出 LetterRoost（信巢）？", isPresented: $confirmLogout, titleVisibility: .visible) {
                Button("退出登录", role: .destructive) {
                    Task {
                        await store.session.logout()
                        dismiss()
                    }
                }
                Button("取消", role: .cancel) {}
            } message: {
                Text("将吊销本机原生会话并立即清空钥匙串令牌、本机只读快照缓存、联系人索引及临时附件预览文件。服务端归档邮件不受影响。")
            }
            .alert("提示", isPresented: Binding(get: { notice != nil }, set: { if !$0 { notice = nil } })) {
                Button("好", role: .cancel) {}
            } message: {
                Text(notice ?? "")
            }
        }
        // P1-4 fix: attach reauth presenter OUTSIDE NavigationStack so pushing SecurityCenterView
        // via NavigationLink does not fire Form.onDisappear and pop the Settings reauth host.
        .lrReauthPresenter(session: store.session, preferences: preferences, hostID: reauthHostID)
        #if os(macOS)
        .frame(minWidth: 520, minHeight: 560)
        #endif
    }

    private var appearanceAndDisplaySection: some View {
        Section("显示与外观") {
            Picker("外观模式", selection: $preferences.appearanceMode) {
                ForEach(AppearanceMode.allCases) { mode in
                    Text(mode.label).tag(mode)
                }
            }
            .pickerStyle(.segmented)

            Picker("默认正文视图", selection: $preferences.defaultBodyViewMode) {
                ForEach(DefaultBodyViewMode.allCases) { mode in
                    Text(mode.label).tag(mode)
                }
            }

            HStack(alignment: .top, spacing: DesignTokens.Spacing.sm) {
                Image(systemName: "shield.lefthalf.filled")
                    .foregroundStyle(DesignTokens.info)
                Text("远程图片默认拦截防追踪，仅可在单封邮件阅读器中按需临时加载。")
                    .font(.caption)
                    .foregroundStyle(DesignTokens.textSecondary)
            }
        }
    }

    private var localPrivacySection: some View {
        Section("本机安全与隐私") {
            Toggle(isOn: $preferences.biometricLockEnabled) {
                VStack(alignment: .leading, spacing: 2) {
                    Text("Face ID / Touch ID 应用锁")
                    Text("离开后台超过设定时长后，返回时需验证本机身份（支持系统密码兜底）")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textSecondary)
                }
            }

            if preferences.biometricLockEnabled {
                Picker("自动锁定超时", selection: $preferences.biometricLockTimeout) {
                    ForEach(BiometricLockTimeout.allCases) { option in
                        Text(option.label).tag(option)
                    }
                }
            }

            Toggle(isOn: $preferences.privacyMaskEnabled) {
                VStack(alignment: .leading, spacing: 2) {
                    Text("后台隐私遮罩")
                    #if os(macOS)
                    Text("仅在隐藏应用（⌘H）时遮罩内容，窗口失焦对照办公不黑屏")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textSecondary)
                    #else
                    Text("仅在退入后台多任务切换器时遮罩，下拉通知中心与面容弹窗绝不闪烁")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textSecondary)
                    #endif
                }
            }
        }
    }

    private var securityCenterSection: some View {
        Section("安全与令牌") {
            NavigationLink {
                SecurityCenterView(session: store.session)
            } label: {
                HStack(spacing: DesignTokens.Spacing.md) {
                    Image(systemName: "lock.shield.fill")
                        .foregroundStyle(DesignTokens.brand)
                        .frame(width: 24)
                    VStack(alignment: .leading, spacing: 2) {
                        Text("安全中心（TOTP / 活跃设备 / API 令牌）")
                            .font(.subheadline.weight(.medium))
                        Text(store.session.session?.totpEnabled == true
                             ? "两步验证已启用 · 剩余 \(store.session.session?.remainingRecoveryCodes ?? 0) 组恢复码"
                             : "管理两步验证、活跃设备踢出与 API 令牌")
                            .font(.caption)
                            .foregroundStyle(DesignTokens.textSecondary)
                            .monospacedDigit()
                    }
                }
            }
        }
    }

    private var connectionAndAccountsSection: some View {
        Section("连接与邮箱账号") {
            if let current = store.session.session {
                LabeledContent("服务器") {
                    Text(current.site.base.absoluteString)
                        .font(.caption.monospaced())
                        .foregroundStyle(DesignTokens.textSecondary)
                        .textSelection(.enabled)
                }
                LabeledContent("当前设备") {
                    Text(current.deviceLabel)
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textSecondary)
                }
                LabeledContent("令牌到期") {
                    Text(MailDateFormatting.fullDateTime(current.expiresAt))
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textSecondary)
                        .monospacedDigit()
                }
            }

            ForEach(store.nav?.accounts ?? []) { acc in
                HStack(spacing: DesignTokens.Spacing.sm) {
                    AccountColorDot(accountID: acc.id, size: 8)
                    VStack(alignment: .leading, spacing: 2) {
                        HStack(spacing: 5) {
                            Text(acc.label).font(.subheadline.weight(.medium))
                            if acc.isWork {
                                Text("工作")
                                    .font(.caption2.weight(.semibold))
                                    .foregroundStyle(DesignTokens.danger)
                                    .padding(.horizontal, 5)
                                    .padding(.vertical, 1)
                                    .background(DesignTokens.dangerSoft, in: Capsule())
                            }
                        }
                        Text(acc.email)
                            .font(.caption)
                            .foregroundStyle(DesignTokens.textSecondary)
                    }
                    Spacer()
                    Button {
                        syncAccount(acc)
                    } label: {
                        if isSyncingAccountID == acc.id {
                            ProgressView().controlSize(.small)
                        } else {
                            Text("同步")
                        }
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                    .disabled(isSyncingAccountID != nil)
                }
            }
        }
    }

    private var localStorageSection: some View {
        Section("本地只读缓存") {
            LabeledContent("列表轻快照占用") {
                Text(ByteCountFormatter.string(fromByteCount: cacheBytes, countStyle: .file))
                    .monospacedDigit()
                    .foregroundStyle(DesignTokens.textSecondary)
            }
            LabeledContent("自动补全联系人") {
                Text("\(contactCount) 条")
                    .monospacedDigit()
                    .foregroundStyle(DesignTokens.textSecondary)
            }
            Text("工作邮箱摘要、邮件正文、草稿与附件原件永不持久落盘。")
                .font(.caption)
                .foregroundStyle(DesignTokens.textTertiary)
            Button("清空本地缓存", role: .destructive) {
                confirmClearCache = true
            }
        }
    }

    private var advancedSection: some View {
        Section("高级管理（低频）") {
            Button {
                if let onOpenFullWeb {
                    dismiss()
                    onOpenFullWeb()
                } else {
                    showFullWebSheet = true
                }
            } label: {
                Label("打开完整网页版", systemImage: "globe")
            }

            if let baseURL = store.session.session?.site.base {
                Button {
                    openURL(baseURL)
                } label: {
                    Label("在系统浏览器打开", systemImage: "safari")
                }
            }

            Text("添加/删除邮箱账号、配置分拣规则、Webhook 与新建 MCP 令牌请在完整网页版操作。")
                .font(.caption)
                .foregroundStyle(DesignTokens.textTertiary)
        }
    }

    private var logoutSection: some View {
        Section {
            Button(role: .destructive) {
                confirmLogout = true
            } label: {
                Label("退出登录", systemImage: "rectangle.portrait.and.arrow.right")
                    .frame(maxWidth: .infinity, alignment: .center)
            }
        }
    }

    private func refreshStorageStats() async {
        guard let scope = store.session.currentScope else { return }
        cacheBytes = await store.session.cacheStore.totalBytes(origin: scope.origin, subjectId: scope.subjectId)
        contactCount = await store.session.contactIndex.count(scope: scope)
    }

    private func syncAccount(_ acc: MailNavigation.Account) {
        isSyncingAccountID = acc.id
        Task {
            defer { isSyncingAccountID = nil }
            do {
                try await store.syncAccount(id: acc.id)
                notice = "已为「\(acc.label)」排队同步任务，稍后刷新列表即可查看。"
            } catch {
                notice = error.localizedDescription
            }
        }
    }
}
