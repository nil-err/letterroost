import Foundation

public enum BiometricLockTimeout: Int, CaseIterable, Identifiable, Codable, Sendable {
    case immediate = 0
    case oneMinute = 60
    case fiveMinutes = 300

    public var id: Int { rawValue }

    public var label: String {
        switch self {
        case .immediate: return "立即"
        case .oneMinute: return "1 分钟"
        case .fiveMinutes: return "5 分钟"
        }
    }

    public var seconds: TimeInterval { TimeInterval(rawValue) }
}

public enum DefaultBodyViewMode: String, CaseIterable, Identifiable, Codable, Sendable {
    case html
    case plainText

    public var id: String { rawValue }

    public var label: String {
        switch self {
        case .html: return "排版视图（浅色阅读纸）"
        case .plainText: return "纯文本"
        }
    }
}

/// Pure, unit-testable privacy mask rules aligned with DESIGN_SYSTEM.md §2.5 & AUTH_SECURITY_SPEC.md §1.4:
/// - iOS: ONLY active when `scenePhase == .background`. NEVER intercepts `.inactive` (Notification Center,
///   Control Center, Face ID prompt, camera, or document picker).
/// - macOS: NEVER obscures unfocused windows; only active when `NSApplication.shared.isHidden == true`.
public enum PrivacyMaskEvaluator: Sendable {
    public enum Phase: Equatable, Sendable {
        case active
        case inactive
        case background
    }

    public static func shouldObscureIOS(privacyMaskEnabled: Bool, scenePhase: Phase) -> Bool {
        privacyMaskEnabled && scenePhase == .background
    }

    public static func shouldObscureMacOS(privacyMaskEnabled: Bool, isApplicationHidden: Bool) -> Bool {
        privacyMaskEnabled && isApplicationHidden
    }
}

/// Pure, unit-testable biometric app-lock timing rules.
public enum AppLockEvaluator: Sendable {
    public static func shouldRequireColdStartLock(
        biometricLockEnabled: Bool,
        isAuthenticated: Bool
    ) -> Bool {
        biometricLockEnabled && isAuthenticated
    }

    public static func shouldRequireUnlock(
        biometricLockEnabled: Bool,
        isAuthenticated: Bool,
        timeout: BiometricLockTimeout,
        backgroundedAt: Date?,
        now: Date
    ) -> Bool {
        guard biometricLockEnabled, isAuthenticated, let backgroundedAt else {
            return false
        }
        let elapsed = now.timeIntervalSince(backgroundedAt)
        if timeout == .immediate {
            return true
        }
        return elapsed >= timeout.seconds
    }
}

/// Shared security overlay state mirrored across ALL app windows and modal sheets (P1-5).
@MainActor
@Observable
public final class AppSecurityOverlayState {
    public var isBiometricLocked: Bool
    public var biometricUnlockError: String?
    public var isPrivacyMaskActive: Bool = false
    public var backgroundedAt: Date?

    public init(biometricLockEnabled: Bool, isAuthenticated: Bool) {
        self.isBiometricLocked = AppLockEvaluator.shouldRequireColdStartLock(
            biometricLockEnabled: biometricLockEnabled,
            isAuthenticated: isAuthenticated
        )
    }

    public func handleAuthenticationChange(isAuthenticated: Bool) {
        if !isAuthenticated {
            isBiometricLocked = false
            biometricUnlockError = nil
            isPrivacyMaskActive = false
            backgroundedAt = nil
        }
    }

    public func updateIOSPhase(_ phase: PrivacyMaskEvaluator.Phase, preferences: AppPreferences, isAuthenticated: Bool, now: Date = Date()) -> Bool {
        isPrivacyMaskActive = isAuthenticated && PrivacyMaskEvaluator.shouldObscureIOS(
            privacyMaskEnabled: preferences.privacyMaskEnabled,
            scenePhase: phase
        )
        switch phase {
        case .background:
            if isAuthenticated {
                backgroundedAt = now
            }
            return false
        case .active:
            return evaluateResumeLock(preferences: preferences, isAuthenticated: isAuthenticated, now: now)
        case .inactive:
            // CRITICAL: NEVER trigger privacy mask or lock on `.inactive`.
            return false
        }
    }

    public func updateMacHidden(_ hidden: Bool, preferences: AppPreferences, isAuthenticated: Bool, now: Date = Date()) -> Bool {
        isPrivacyMaskActive = isAuthenticated && PrivacyMaskEvaluator.shouldObscureMacOS(
            privacyMaskEnabled: preferences.privacyMaskEnabled,
            isApplicationHidden: hidden
        )
        if hidden {
            if isAuthenticated {
                backgroundedAt = now
            }
            return false
        }
        return evaluateResumeLock(preferences: preferences, isAuthenticated: isAuthenticated, now: now)
    }

    public func evaluateResumeLock(preferences: AppPreferences, isAuthenticated: Bool, now: Date = Date()) -> Bool {
        guard isAuthenticated else { return false }
        let needsLock = AppLockEvaluator.shouldRequireUnlock(
            biometricLockEnabled: preferences.biometricLockEnabled,
            isAuthenticated: isAuthenticated,
            timeout: preferences.biometricLockTimeout,
            backgroundedAt: backgroundedAt,
            now: now
        )
        backgroundedAt = nil
        if needsLock {
            isBiometricLocked = true
            return true
        }
        return isBiometricLocked
    }
}

/// Non-sensitive local user preferences (NEVER stores credentials, tokens, passwords, or email content).
@MainActor
@Observable
public final class AppPreferences {
    public enum Keys {
        public static let appearanceMode = "appearance.mode"
        public static let privacyMaskEnabled = "settings.privacyMaskEnabled"
        public static let biometricLockEnabled = "security.biometricLockEnabled"
        public static let biometricLockTimeout = "security.biometricLockTimeout"
        public static let defaultBodyViewMode = "settings.defaultBodyViewMode"
        public static let lastServerURL = "auth.lastServerURL"
    }

    private let defaults: UserDefaults

    public var appearanceModeRaw: String {
        didSet { defaults.set(appearanceModeRaw, forKey: Keys.appearanceMode) }
    }

    public var privacyMaskEnabled: Bool {
        didSet { defaults.set(privacyMaskEnabled, forKey: Keys.privacyMaskEnabled) }
    }

    public var biometricLockEnabled: Bool {
        didSet { defaults.set(biometricLockEnabled, forKey: Keys.biometricLockEnabled) }
    }

    public var biometricLockTimeout: BiometricLockTimeout {
        didSet { defaults.set(biometricLockTimeout.rawValue, forKey: Keys.biometricLockTimeout) }
    }

    public var defaultBodyViewMode: DefaultBodyViewMode {
        didSet { defaults.set(defaultBodyViewMode.rawValue, forKey: Keys.defaultBodyViewMode) }
    }

    public var lastServerURL: String {
        didSet { defaults.set(lastServerURL, forKey: Keys.lastServerURL) }
    }

    public init(defaults: UserDefaults = .standard) {
        self.defaults = defaults
        self.appearanceModeRaw = defaults.string(forKey: Keys.appearanceMode) ?? "system"
        if defaults.object(forKey: Keys.privacyMaskEnabled) != nil {
            self.privacyMaskEnabled = defaults.bool(forKey: Keys.privacyMaskEnabled)
        } else {
            self.privacyMaskEnabled = true
        }
        self.biometricLockEnabled = defaults.bool(forKey: Keys.biometricLockEnabled)
        let rawTimeout = defaults.integer(forKey: Keys.biometricLockTimeout)
        self.biometricLockTimeout = BiometricLockTimeout(rawValue: rawTimeout) ?? .oneMinute
        let rawBody = defaults.string(forKey: Keys.defaultBodyViewMode) ?? DefaultBodyViewMode.html.rawValue
        self.defaultBodyViewMode = DefaultBodyViewMode(rawValue: rawBody) ?? .html
        self.lastServerURL = defaults.string(forKey: Keys.lastServerURL) ?? ""
    }
}
