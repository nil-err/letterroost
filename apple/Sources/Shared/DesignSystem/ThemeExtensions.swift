import LocalAuthentication
import SwiftUI

public extension AppPreferences {
    var appearanceMode: AppearanceMode {
        get { AppearanceMode(rawValue: appearanceModeRaw) ?? .system }
        set { appearanceModeRaw = newValue.rawValue }
    }
}

public extension DesignTokens {
    enum ReadingPaper: Sendable {
        public static let background = Color(red: 1.0, green: 1.0, blue: 1.0)
        public static let textPrimary = Color(red: 16.0 / 255.0, green: 24.0 / 255.0, blue: 40.0 / 255.0)
        public static let textSecondary = Color(red: 71.0 / 255.0, green: 84.0 / 255.0, blue: 103.0 / 255.0)
        public static let link = Color(red: 29.0 / 255.0, green: 78.0 / 255.0, blue: 216.0 / 255.0)
        public static let lightBorder = Color(red: 229.0 / 255.0, green: 232.0 / 255.0, blue: 238.0 / 255.0)
        public static let darkBorder = Color.white.opacity(0.14)
        public static let cornerRadius: CGFloat = DesignTokens.Radius.sheet
    }
}

public struct AvatarCircleView: View {
    let seedKey: String
    let displayName: String
    let size: CGFloat

    public init(seedKey: String, displayName: String, size: CGFloat = 38) {
        self.seedKey = seedKey
        self.displayName = displayName
        self.size = size
    }

    public var body: some View {
        let palette = DesignTokens.Domain.avatarPalette
        let idx = AvatarHash.paletteIndex(for: seedKey, count: palette.count)
        let colors = palette[idx]
        let initials = AvatarHash.initials(for: displayName)

        ZStack {
            Circle().fill(colors.background)
            if initials.isEmpty {
                Image(systemName: "person.fill")
                    .font(.system(size: size * 0.42, weight: .semibold))
                    .foregroundStyle(colors.foreground)
            } else {
                Text(initials)
                    .font(.system(size: size * (initials.count > 1 ? 0.36 : 0.42), weight: .semibold))
                    .foregroundStyle(colors.foreground)
            }
        }
        .frame(width: size, height: size)
        .accessibilityHidden(true)
    }
}

public struct AccountColorDot: View {
    let accountID: String
    let size: CGFloat

    public init(accountID: String, size: CGFloat = 6) {
        self.accountID = accountID
        self.size = size
    }

    public var body: some View {
        let palette = DesignTokens.Domain.avatarPalette
        let idx = AvatarHash.accountDotIndex(for: accountID)
        Circle()
            .fill(palette[idx % palette.count].foreground)
            .frame(width: size, height: size)
            .accessibilityHidden(true)
    }
}

/// Top 2pt zero-layout-shift indeterminate linear progress bar.
public struct TopProgressBar: View {
    let isActive: Bool
    @State private var phase: CGFloat = -0.35

    public init(isActive: Bool) {
        self.isActive = isActive
    }

    public var body: some View {
        GeometryReader { proxy in
            if isActive {
                ZStack(alignment: .leading) {
                    DesignTokens.brand.opacity(0.18)
                    Rectangle()
                        .fill(DesignTokens.brand)
                        .frame(width: max(48, proxy.size.width * 0.32))
                        .offset(x: phase * proxy.size.width)
                }
                .onAppear {
                    phase = -0.35
                    withAnimation(.linear(duration: 1.05).repeatForever(autoreverses: false)) {
                        phase = 1.05
                    }
                }
                .onDisappear {
                    phase = -0.35
                }
            }
        }
        .frame(height: 2)
        .clipped()
        .opacity(isActive ? 1 : 0)
        .animation(.easeInOut(duration: 0.2), value: isActive)
        .allowsHitTesting(false)
    }
}

/// Light Reading Paper wrapper card for HTML email bodies and rich HTML draft previews.
public struct LightReadingPaperCard<Content: View>: View {
    @Environment(\.colorScheme) private var colorScheme
    let horizontalPadding: CGFloat
    let verticalPadding: CGFloat
    @ViewBuilder let content: () -> Content

    public init(
        horizontalPadding: CGFloat = 16,
        verticalPadding: CGFloat = 14,
        @ViewBuilder content: @escaping () -> Content
    ) {
        self.horizontalPadding = horizontalPadding
        self.verticalPadding = verticalPadding
        self.content = content
    }

    public var body: some View {
        let shape = RoundedRectangle(cornerRadius: DesignTokens.ReadingPaper.cornerRadius, style: .continuous)
        content()
            .padding(.horizontal, horizontalPadding)
            .padding(.vertical, verticalPadding)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(DesignTokens.ReadingPaper.background, in: shape)
            .overlay(
                shape.stroke(
                    colorScheme == .dark ? DesignTokens.ReadingPaper.darkBorder : DesignTokens.ReadingPaper.lightBorder,
                    lineWidth: colorScheme == .dark ? 1 : 0.75
                )
            )
            .shadow(
                color: colorScheme == .dark ? Color.black.opacity(0.32) : Color.black.opacity(0.04),
                radius: colorScheme == .dark ? 10 : 6,
                y: colorScheme == .dark ? 3 : 2
            )
    }
}

public struct PrivacyOverlayView: View {
    let isBiometricLocked: Bool
    let unlockError: String?
    let onUnlock: (() -> Void)?

    public init(isBiometricLocked: Bool = false, unlockError: String? = nil, onUnlock: (() -> Void)? = nil) {
        self.isBiometricLocked = isBiometricLocked
        self.unlockError = unlockError
        self.onUnlock = onUnlock
    }

    public var body: some View {
        ZStack {
            DesignTokens.bgCanvas.ignoresSafeArea()
            VStack(spacing: DesignTokens.Spacing.lg) {
                RoundedRectangle(cornerRadius: 20, style: .continuous)
                    .fill(DesignTokens.brandFill)
                    .frame(width: 72, height: 72)
                    .overlay {
                        Image(systemName: isBiometricLocked ? "lock.shield.fill" : "envelope.fill")
                            .font(.system(size: 32, weight: .semibold))
                            .foregroundStyle(DesignTokens.textOnFill)
                    }
                Text("LetterRoost（信巢）")
                    .font(.title3.weight(.bold))
                    .foregroundStyle(DesignTokens.textPrimary)
                if isBiometricLocked {
                    Text("应用已锁定，请验证本机身份以继续访问")
                        .font(.footnote)
                        .foregroundStyle(DesignTokens.textSecondary)
                        .multilineTextAlignment(.center)
                    if let unlockError, !unlockError.isEmpty {
                        Text(unlockError)
                            .font(.caption)
                            .foregroundStyle(DesignTokens.danger)
                    }
                    if let onUnlock {
                        Button(action: onUnlock) {
                            Label("解锁", systemImage: "faceid")
                                .font(.subheadline.weight(.semibold))
                                .padding(.horizontal, 24)
                                .padding(.vertical, 10)
                        }
                        .buttonStyle(.borderedProminent)
                        .tint(DesignTokens.brandFill)
                    }
                }
            }
            .padding(DesignTokens.Spacing.xxl)
        }
    }
}

public enum BiometricAuthenticator: Sendable {
    public static func canEvaluateDeviceAuthentication() -> Bool {
        let context = LAContext()
        var error: NSError?
        return context.canEvaluatePolicy(.deviceOwnerAuthentication, error: &error)
    }

    public static func evaluate(reason: String) async -> Result<Void, Error> {
        let context = LAContext()
        var authError: NSError?
        guard context.canEvaluatePolicy(.deviceOwnerAuthentication, error: &authError) else {
            return .failure(authError ?? NSError(domain: "LetterRoostAuth", code: -1, userInfo: [NSLocalizedDescriptionKey: "本机未启用面容/触控 ID 或设备密码。"]))
        }
        return await withCheckedContinuation { continuation in
            context.evaluatePolicy(.deviceOwnerAuthentication, localizedReason: reason) { success, error in
                if success {
                    continuation.resume(returning: .success(()))
                } else {
                    continuation.resume(returning: .failure(error ?? NSError(domain: "LetterRoostAuth", code: -2, userInfo: [NSLocalizedDescriptionKey: "身份验证未通过。"])))
                }
            }
        }
    }
}

// MARK: - Environment-Propagated Security Overlay (P1-5) & Host-Scoped Reauth Sheet (P1-4)

private struct SecurityOverlayEnvKey: EnvironmentKey {
    static let defaultValue: AppSecurityOverlayState? = nil
}

private struct SecurityAuthenticatedEnvKey: EnvironmentKey {
    static let defaultValue: Bool = false
}

private struct SecurityUnlockActionEnvKey: EnvironmentKey {
    static let defaultValue: (@MainActor () -> Void)? = nil
}

public extension EnvironmentValues {
    var lrSecurityOverlayState: AppSecurityOverlayState? {
        get { self[SecurityOverlayEnvKey.self] }
        set { self[SecurityOverlayEnvKey.self] = newValue }
    }

    var lrIsAuthenticated: Bool {
        get { self[SecurityAuthenticatedEnvKey.self] }
        set { self[SecurityAuthenticatedEnvKey.self] = newValue }
    }

    var lrBiometricUnlockAction: (@MainActor () -> Void)? {
        get { self[SecurityUnlockActionEnvKey.self] }
        set { self[SecurityUnlockActionEnvKey.self] = newValue }
    }
}

private struct SecurityOverlayModifier: ViewModifier {
    @Environment(\.lrSecurityOverlayState) private var overlayState
    @Environment(\.lrIsAuthenticated) private var isAuthenticated
    @Environment(\.lrBiometricUnlockAction) private var unlockAction

    func body(content: Content) -> some View {
        ZStack {
            content
            if isAuthenticated, let overlayState {
                if overlayState.isBiometricLocked {
                    PrivacyOverlayView(
                        isBiometricLocked: true,
                        unlockError: overlayState.biometricUnlockError,
                        onUnlock: unlockAction
                    )
                    .zIndex(100)
                } else if overlayState.isPrivacyMaskActive {
                    PrivacyOverlayView(isBiometricLocked: false)
                        .allowsHitTesting(false)
                        .zIndex(90)
                }
            }
        }
    }
}

private struct ReauthHostModifier: ViewModifier {
    let session: SessionCoordinator
    let preferences: AppPreferences
    let hostID: String

    @State private var activeRequestID: UUID?

    func body(content: Content) -> some View {
        content
            .onAppear {
                session.pushReauthHost(hostID)
            }
            .onDisappear {
                session.popReauthHost(hostID)
            }
            .sheet(
                item: Binding(
                    get: { session.pendingReauth?.hostID == hostID ? session.pendingReauth : nil },
                    set: { next in
                        if next == nil {
                            let targetID = activeRequestID ?? (session.pendingReauth?.hostID == hostID ? session.pendingReauth?.id : nil)
                            if let targetID {
                                session.finishReauthPrompt(requestID: targetID, succeeded: false)
                            }
                        }
                    }
                ),
                onDismiss: {
                    let dismissedID = activeRequestID
                    activeRequestID = nil
                    if let dismissedID {
                        session.finishReauthPrompt(requestID: dismissedID, succeeded: false)
                    } else if let pending = session.pendingReauth, pending.hostID == hostID {
                        session.finishReauthPrompt(requestID: pending.id, succeeded: false)
                    }
                }
            ) { req in
                ReauthSheet(session: session, request: req)
                    .onAppear { activeRequestID = req.id }
                    .preferredColorScheme(preferences.appearanceMode.colorScheme)
                    .lrSecurityOverlay()
            }
    }
}

public extension View {
    func lrSecurityOverlay() -> some View {
        modifier(SecurityOverlayModifier())
    }

    func lrReauthPresenter(session: SessionCoordinator, preferences: AppPreferences, hostID: String) -> some View {
        modifier(ReauthHostModifier(session: session, preferences: preferences, hostID: hostID))
    }
}
