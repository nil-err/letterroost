import SwiftUI

#if os(macOS)
import AppKit
#endif

/// Shared command bridge for macOS menu bar shortcuts (`⌘N`, `⌘R`, `⌘⇧R`, `⌘⇧F`, `⌘⇧U`, `⌘⇧L`, `⌘⌥R`, `⌘K`, `⌘F`).
@MainActor
@Observable
public final class MacCommandRouter {
    public var canOperateOnSelection = false
    public var canOperateOnSingleMessage = false
    public var canArchiveSelection = false

    public var onComposeNew: (() -> Void)?
    public var onRefresh: (() -> Void)?
    public var onQuickSwitcher: (() -> Void)?
    public var onFocusSearch: (() -> Void)?
    public var onReply: (() -> Void)?
    public var onReplyAll: (() -> Void)?
    public var onForward: (() -> Void)?
    public var onToggleRead: (() -> Void)?
    public var onToggleStar: (() -> Void)?
    public var onArchive: (() -> Void)?

    public init() {}
}

/// Manages independent compose window payloads on macOS.
@MainActor
@Observable
public final class ComposeWindowManager {
    private var seedsByID: [UUID: MailDraftSeed] = [:]

    public init() {}

    public func register(_ seed: MailDraftSeed) -> UUID {
        seedsByID[seed.id] = seed
        return seed.id
    }

    public func seed(for id: UUID) -> MailDraftSeed? {
        seedsByID[id]
    }

    public func release(_ id: UUID) {
        seedsByID.removeValue(forKey: id)
    }
}

@main
@MainActor
struct LetterRoostApp: App {
    @State private var session: SessionCoordinator
    @State private var store: MailStore
    @State private var securityOverlay: AppSecurityOverlayState
    @State private var commandRouter = MacCommandRouter()
    @State private var composeWindows = ComposeWindowManager()
    @State private var isPromptingBiometrics = false

    @Environment(\.scenePhase) private var scenePhase

    init() {
        let coordinator = SessionCoordinator()
        let mailStore = MailStore(session: coordinator)
        // P1-5 fix: If biometric lock is enabled AND a session is restored on cold start,
        // lock immediately BEFORE exposing inbox/mail content!
        let overlay = AppSecurityOverlayState(
            biometricLockEnabled: coordinator.preferences.biometricLockEnabled,
            isAuthenticated: coordinator.isAuthenticated
        )
        _session = State(initialValue: coordinator)
        _store = State(initialValue: mailStore)
        _securityOverlay = State(initialValue: overlay)
    }

    private var preferences: AppPreferences { session.preferences }

    var body: some Scene {
        WindowGroup {
            rootContainer
                .lrSecurityOverlay()
                .lrReauthPresenter(session: session, preferences: preferences, hostID: "root")
                .environment(\.lrSecurityOverlayState, securityOverlay)
                .environment(\.lrIsAuthenticated, session.isAuthenticated)
                .environment(\.lrBiometricUnlockAction, triggerBiometricUnlock)
                .tint(DesignTokens.brand)
                .preferredColorScheme(preferences.appearanceMode.colorScheme)
        }
        #if os(macOS)
        .defaultSize(width: 1180, height: 760)
        .commands {
            macCommands
        }
        #endif

        #if os(macOS)
        WindowGroup("写邮件", id: "compose", for: UUID.self) { $windowID in
            Group {
                if session.isAuthenticated,
                   let windowID,
                   let seed = composeWindows.seed(for: windowID) {
                    ComposerView(session: session, seed: seed) {
                        Task { await store.refresh() }
                    }
                    .onDisappear { composeWindows.release(windowID) }
                } else if session.isAuthenticated {
                    ComposerView(session: session, seed: MailDraftSeed(account: store.filter.account)) {
                        Task { await store.refresh() }
                    }
                } else {
                    Text("请先在主窗口登录 LetterRoost（信巢）")
                        .foregroundStyle(DesignTokens.textSecondary)
                        .frame(minWidth: 360, minHeight: 200)
                }
            }
            // P1-5 fix: Apply lock & privacy overlay to independent macOS Compose window as well.
            .lrSecurityOverlay()
            .environment(\.lrSecurityOverlayState, securityOverlay)
            .environment(\.lrIsAuthenticated, session.isAuthenticated)
            .environment(\.lrBiometricUnlockAction, triggerBiometricUnlock)
            .tint(DesignTokens.brand)
            .preferredColorScheme(preferences.appearanceMode.colorScheme)
        }
        .defaultSize(width: 680, height: 600)

        Settings {
            Group {
                if session.isAuthenticated {
                    SettingsView(store: store, preferences: preferences)
                } else {
                    Text("登录后可配置外观、安全中心与活跃设备。")
                        .foregroundStyle(DesignTokens.textSecondary)
                        .padding(32)
                        .frame(minWidth: 400, minHeight: 220)
                }
            }
            // P1-5 fix: Apply lock & privacy overlay to standalone macOS Settings window as well.
            .lrSecurityOverlay()
            .environment(\.lrSecurityOverlayState, securityOverlay)
            .environment(\.lrIsAuthenticated, session.isAuthenticated)
            .environment(\.lrBiometricUnlockAction, triggerBiometricUnlock)
            .tint(DesignTokens.brand)
            .preferredColorScheme(preferences.appearanceMode.colorScheme)
        }
        #endif
    }

    private var rootContainer: some View {
        Group {
            if session.isAuthenticated {
                #if os(iOS)
                iOSRootView(store: store, preferences: preferences)
                #elseif os(macOS)
                MacRootView(
                    store: store,
                    preferences: preferences,
                    commandRouter: commandRouter,
                    composeWindows: composeWindows
                )
                #endif
            } else {
                LoginView(session: session, preferences: preferences)
            }
        }
        .onChange(of: session.isAuthenticated) { _, authenticated in
            securityOverlay.handleAuthenticationChange(isAuthenticated: authenticated)
            if authenticated {
                Task { await store.bootstrap() }
            }
        }
        .task {
            if session.isAuthenticated {
                if securityOverlay.isBiometricLocked {
                    triggerBiometricUnlock()
                }
                await store.bootstrap()
                await session.refreshTokenIfNeeded()
            }
        }
        #if os(iOS)
        .onChange(of: scenePhase) { _, newPhase in
            handleIOSScenePhase(newPhase)
        }
        #elseif os(macOS)
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didHideNotification)) { _ in
            _ = securityOverlay.updateMacHidden(true, preferences: preferences, isAuthenticated: session.isAuthenticated)
        }
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didUnhideNotification)) { _ in
            let needsPrompt = securityOverlay.updateMacHidden(false, preferences: preferences, isAuthenticated: session.isAuthenticated)
            if needsPrompt { triggerBiometricUnlock() }
            Task { await store.refreshOnForegroundIfStale() }
        }
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)) { _ in
            let needsPrompt = securityOverlay.updateMacHidden(false, preferences: preferences, isAuthenticated: session.isAuthenticated)
            if needsPrompt { triggerBiometricUnlock() }
            Task { await store.refreshOnForegroundIfStale() }
        }
        #endif
    }

    #if os(iOS)
    private func handleIOSScenePhase(_ newPhase: ScenePhase) {
        let mapped: PrivacyMaskEvaluator.Phase = switch newPhase {
        case .active: .active
        case .inactive: .inactive
        case .background: .background
        @unknown default: .active
        }
        let needsUnlock = securityOverlay.updateIOSPhase(
            mapped,
            preferences: preferences,
            isAuthenticated: session.isAuthenticated
        )
        if mapped == .active {
            if needsUnlock {
                triggerBiometricUnlock()
            }
            if session.isAuthenticated {
                Task { await store.refreshOnForegroundIfStale() }
            }
        }
    }
    #endif

    private func triggerBiometricUnlock() {
        guard !isPromptingBiometrics, securityOverlay.isBiometricLocked else { return }
        isPromptingBiometrics = true
        securityOverlay.biometricUnlockError = nil
        Task {
            defer { isPromptingBiometrics = false }
            let result = await BiometricAuthenticator.evaluate(reason: "验证身份以解锁 LetterRoost（信巢）")
            switch result {
            case .success:
                securityOverlay.isBiometricLocked = false
                securityOverlay.biometricUnlockError = nil
            case .failure(let error):
                securityOverlay.biometricUnlockError = error.localizedDescription
            }
        }
    }

    #if os(macOS)
    @CommandsBuilder
    private var macCommands: some Commands {
        CommandGroup(replacing: .newItem) {
            Button("新建邮件") {
                commandRouter.onComposeNew?()
            }
            .keyboardShortcut("n", modifiers: .command)
            .disabled(!session.isAuthenticated || securityOverlay.isBiometricLocked)
        }

        CommandMenu("邮件") {
            Button("回复") {
                commandRouter.onReply?()
            }
            .keyboardShortcut("r", modifiers: .command)
            .disabled(!commandRouter.canOperateOnSingleMessage || securityOverlay.isBiometricLocked)

            Button("全部回复") {
                commandRouter.onReplyAll?()
            }
            .keyboardShortcut("r", modifiers: [.command, .shift])
            .disabled(!commandRouter.canOperateOnSingleMessage || securityOverlay.isBiometricLocked)

            Button("转发") {
                commandRouter.onForward?()
            }
            .keyboardShortcut("f", modifiers: [.command, .shift])
            .disabled(!commandRouter.canOperateOnSingleMessage || securityOverlay.isBiometricLocked)

            Divider()

            Button("切换已读 / 未读") {
                commandRouter.onToggleRead?()
            }
            .keyboardShortcut("u", modifiers: [.command, .shift])
            .disabled(!commandRouter.canOperateOnSelection || securityOverlay.isBiometricLocked)

            Button("切换星标") {
                commandRouter.onToggleStar?()
            }
            .keyboardShortcut("l", modifiers: [.command, .shift])
            .disabled(!commandRouter.canOperateOnSelection || securityOverlay.isBiometricLocked)

            Button("归档（移出线上）") {
                commandRouter.onArchive?()
            }
            .disabled(!commandRouter.canArchiveSelection || securityOverlay.isBiometricLocked)

            Divider()

            Button("刷新列表") {
                commandRouter.onRefresh?()
            }
            .keyboardShortcut("r", modifiers: [.command, .option])
            .disabled(!session.isAuthenticated || securityOverlay.isBiometricLocked)
        }

        CommandMenu("导航") {
            Button("快速切换邮箱与文件夹…") {
                commandRouter.onQuickSwitcher?()
            }
            .keyboardShortcut("k", modifiers: .command)
            .disabled(!session.isAuthenticated || securityOverlay.isBiometricLocked)

            Button("搜索邮件") {
                commandRouter.onFocusSearch?()
            }
            .keyboardShortcut("f", modifiers: .command)
            .disabled(!session.isAuthenticated || securityOverlay.isBiometricLocked)
        }
    }
    #endif
}
