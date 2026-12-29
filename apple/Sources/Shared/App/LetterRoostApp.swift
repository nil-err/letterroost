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
    @State private var commandRouter = MacCommandRouter()
    @State private var composeWindows = ComposeWindowManager()
    @State private var isBiometricLocked = false
    @State private var biometricUnlockError: String?
    @State private var backgroundedAt: Date?
    @State private var isMacHidden = false

    @Environment(\.scenePhase) private var scenePhase

    init() {
        let coordinator = SessionCoordinator()
        let mailStore = MailStore(session: coordinator)
        _session = State(initialValue: coordinator)
        _store = State(initialValue: mailStore)
    }

    private var preferences: AppPreferences { session.preferences }

    private var shouldShowPrivacyMask: Bool {
        #if os(iOS)
        let phase: PrivacyMaskEvaluator.Phase = switch scenePhase {
        case .active: .active
        case .inactive: .inactive
        case .background: .background
        @unknown default: .active
        }
        return PrivacyMaskEvaluator.shouldObscureIOS(
            privacyMaskEnabled: preferences.privacyMaskEnabled,
            scenePhase: phase
        )
        #elseif os(macOS)
        return PrivacyMaskEvaluator.shouldObscureMacOS(
            privacyMaskEnabled: preferences.privacyMaskEnabled,
            isApplicationHidden: isMacHidden
        )
        #endif
    }

    var body: some Scene {
        WindowGroup {
            rootContainer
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
            .tint(DesignTokens.brand)
            .preferredColorScheme(preferences.appearanceMode.colorScheme)
        }
        .defaultSize(width: 680, height: 600)

        Settings {
            if session.isAuthenticated {
                SettingsView(store: store, preferences: preferences)
                    .tint(DesignTokens.brand)
                    .preferredColorScheme(preferences.appearanceMode.colorScheme)
            } else {
                Text("登录后可配置外观、安全中心与活跃设备。")
                    .foregroundStyle(DesignTokens.textSecondary)
                    .padding(32)
                    .frame(minWidth: 400, minHeight: 220)
                    .preferredColorScheme(preferences.appearanceMode.colorScheme)
            }
        }
        #endif
    }

    private var rootContainer: some View {
        ZStack {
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

            if isBiometricLocked && session.isAuthenticated {
                PrivacyOverlayView(
                    isBiometricLocked: true,
                    unlockError: biometricUnlockError,
                    onUnlock: triggerBiometricUnlock
                )
                .zIndex(20)
            } else if shouldShowPrivacyMask && session.isAuthenticated {
                PrivacyOverlayView(isBiometricLocked: false)
                    .allowsHitTesting(false)
                    .zIndex(10)
            }
        }
        .sheet(item: Binding(
            get: { session.pendingReauth },
            set: { if $0 == nil { session.finishReauthPrompt(succeeded: false) } }
        )) { req in
            ReauthSheet(session: session, request: req)
                .preferredColorScheme(preferences.appearanceMode.colorScheme)
        }
        .onChange(of: session.isAuthenticated) { _, authenticated in
            if !authenticated {
                isBiometricLocked = false
                biometricUnlockError = nil
                backgroundedAt = nil
            } else {
                Task { await store.bootstrap() }
            }
        }
        .task {
            if session.isAuthenticated {
                await store.bootstrap()
                await session.refreshTokenIfNeeded()
            }
        }
        #if os(iOS)
        .onChange(of: scenePhase) { oldPhase, newPhase in
            handleIOSScenePhase(old: oldPhase, new: newPhase)
        }
        #elseif os(macOS)
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didHideNotification)) { _ in
            isMacHidden = true
            backgroundedAt = Date()
        }
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didUnhideNotification)) { _ in
            isMacHidden = false
            evaluateForegroundResume()
        }
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)) { _ in
            isMacHidden = false
            evaluateForegroundResume()
        }
        #endif
    }

    #if os(iOS)
    private func handleIOSScenePhase(old: ScenePhase, new: ScenePhase) {
        switch new {
        case .background:
            backgroundedAt = Date()
        case .active:
            evaluateForegroundResume()
        case .inactive:
            // CRITICAL: NEVER trigger privacy mask or lock on `.inactive`
            // (protects Notification Center, Control Center, Face ID prompt, and document pickers).
            break
        @unknown default:
            break
        }
    }
    #endif

    private func evaluateForegroundResume() {
        guard session.isAuthenticated else { return }
        if AppLockEvaluator.shouldRequireUnlock(
            biometricLockEnabled: preferences.biometricLockEnabled,
            isAuthenticated: session.isAuthenticated,
            timeout: preferences.biometricLockTimeout,
            backgroundedAt: backgroundedAt,
            now: Date()
        ) {
            isBiometricLocked = true
            triggerBiometricUnlock()
        }
        backgroundedAt = nil
        Task { await store.refreshOnForegroundIfStale() }
    }

    private func triggerBiometricUnlock() {
        biometricUnlockError = nil
        Task {
            let result = await BiometricAuthenticator.evaluate(reason: "验证身份以解锁 LetterRoost（信巢）")
            switch result {
            case .success:
                isBiometricLocked = false
                biometricUnlockError = nil
            case .failure(let error):
                biometricUnlockError = error.localizedDescription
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
            .disabled(!session.isAuthenticated)
        }

        CommandMenu("邮件") {
            Button("回复") {
                commandRouter.onReply?()
            }
            .keyboardShortcut("r", modifiers: .command)
            .disabled(!commandRouter.canOperateOnSingleMessage)

            Button("全部回复") {
                commandRouter.onReplyAll?()
            }
            .keyboardShortcut("r", modifiers: [.command, .shift])
            .disabled(!commandRouter.canOperateOnSingleMessage)

            Button("转发") {
                commandRouter.onForward?()
            }
            .keyboardShortcut("f", modifiers: [.command, .shift])
            .disabled(!commandRouter.canOperateOnSingleMessage)

            Divider()

            Button("切换已读 / 未读") {
                commandRouter.onToggleRead?()
            }
            .keyboardShortcut("u", modifiers: [.command, .shift])
            .disabled(!commandRouter.canOperateOnSelection)

            Button("切换星标") {
                commandRouter.onToggleStar?()
            }
            .keyboardShortcut("l", modifiers: [.command, .shift])
            .disabled(!commandRouter.canOperateOnSelection)

            Button("归档（移出线上）") {
                commandRouter.onArchive?()
            }
            .disabled(!commandRouter.canArchiveSelection)

            Divider()

            Button("刷新列表") {
                commandRouter.onRefresh?()
            }
            .keyboardShortcut("r", modifiers: [.command, .option])
            .disabled(!session.isAuthenticated)
        }

        CommandMenu("导航") {
            Button("快速切换邮箱与文件夹…") {
                commandRouter.onQuickSwitcher?()
            }
            .keyboardShortcut("k", modifiers: .command)
            .disabled(!session.isAuthenticated)

            Button("搜索邮件") {
                commandRouter.onFocusSearch?()
            }
            .keyboardShortcut("f", modifiers: .command)
            .disabled(!session.isAuthenticated)
        }
    }
    #endif
}
