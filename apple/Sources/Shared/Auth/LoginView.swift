import SwiftUI

@MainActor
public struct LoginView: View {
    let session: SessionCoordinator
    let preferences: AppPreferences

    @State private var address = ""
    @State private var username = "admin"
    @State private var password = ""
    @State private var totpCode = ""
    @State private var recoveryCode = ""
    @State private var needsTwoFactor = false
    @State private var useRecoveryCode = false
    @State private var isSubmitting = false
    @State private var errorMessage: String?
    @State private var rateLimitRemaining = 0
    @State private var countdownTask: Task<Void, Never>?

    @FocusState private var focusedField: Field?

    private enum Field: Hashable {
        case address, username, password, totp, recovery
    }

    public init(session: SessionCoordinator, preferences: AppPreferences) {
        self.session = session
        self.preferences = preferences
    }

    private var trimmedServer: String {
        address.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private var trimmedUsername: String {
        username.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private var canSubmit: Bool {
        guard !isSubmitting, rateLimitRemaining == 0,
              !trimmedServer.isEmpty, !trimmedUsername.isEmpty, !password.isEmpty else {
            return false
        }
        if needsTwoFactor {
            if useRecoveryCode {
                return !recoveryCode.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            } else {
                return !totpCode.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            }
        }
        return true
    }

    public var body: some View {
        ZStack {
            DesignTokens.bgCanvas.ignoresSafeArea()
            ScrollView {
                VStack(spacing: DesignTokens.Spacing.xl) {
                    brandHeader
                    loginCard
                }
                .frame(maxWidth: 420)
                .padding(.horizontal, DesignTokens.Spacing.xl)
                .padding(.vertical, 44)
                .frame(maxWidth: .infinity)
            }
        }
        .onAppear {
            if address.isEmpty && !preferences.lastServerURL.isEmpty {
                address = preferences.lastServerURL
            }
            if address.isEmpty {
                focusedField = .address
            } else {
                focusedField = .password
            }
        }
        .onDisappear {
            countdownTask?.cancel()
        }
    }

    private var brandHeader: some View {
        VStack(spacing: DesignTokens.Spacing.md) {
            RoundedRectangle(cornerRadius: 20, style: .continuous)
                .fill(DesignTokens.brandFill)
                .frame(width: 72, height: 72)
                .overlay {
                    Image(systemName: "envelope.open.fill")
                        .font(.system(size: 34, weight: .semibold))
                        .foregroundStyle(DesignTokens.textOnFill)
                }
            VStack(spacing: 4) {
                Text("LetterRoost（信巢）")
                    .font(.title2.weight(.bold))
                    .foregroundStyle(DesignTokens.textPrimary)
                Text("统一邮件归档与安全工作台")
                    .font(.subheadline)
                    .foregroundStyle(DesignTokens.textSecondary)
            }
        }
        .multilineTextAlignment(.center)
    }

    private var loginCard: some View {
        VStack(alignment: .leading, spacing: DesignTokens.Spacing.lg) {
            if let notice = session.sessionExpiredNotice, !notice.isEmpty {
                HStack(alignment: .top, spacing: DesignTokens.Spacing.sm) {
                    Image(systemName: "exclamationmark.circle.fill")
                        .foregroundStyle(DesignTokens.warning)
                    Text(notice)
                        .font(.footnote)
                        .foregroundStyle(DesignTokens.textPrimary)
                }
                .padding(DesignTokens.Spacing.md)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(
                    DesignTokens.warningSoft,
                    in: RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous)
                )
            }

            VStack(alignment: .leading, spacing: 6) {
                Text("服务器地址")
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(DesignTokens.textSecondary)
                TextField("https://mail.example.org", text: $address)
                    .textFieldStyle(.plain)
                    .lrURLKeyboard()
                    .focused($focusedField, equals: .address)
                    .submitLabel(.next)
                    .onSubmit { focusedField = .username }
                    .lrInputChrome()
                Text("仅连接受信任的 HTTPS 实例；令牌严格绑定当前服务器源并存本机钥匙串。")
                    .font(.caption)
                    .foregroundStyle(DesignTokens.textTertiary)
            }

            VStack(alignment: .leading, spacing: 6) {
                Text("用户名")
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(DesignTokens.textSecondary)
                TextField("admin", text: $username)
                    .textFieldStyle(.plain)
                    .lrNoAutocapitalization()
                    .autocorrectionDisabled()
                    .textContentType(.username)
                    .focused($focusedField, equals: .username)
                    .submitLabel(.next)
                    .onSubmit { focusedField = .password }
                    .lrInputChrome()
            }

            VStack(alignment: .leading, spacing: 6) {
                Text("密码")
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(DesignTokens.textSecondary)
                SecureField("请输入密码", text: $password)
                    .textFieldStyle(.plain)
                    .textContentType(.password)
                    .focused($focusedField, equals: .password)
                    .submitLabel(needsTwoFactor ? .next : .go)
                    .onSubmit {
                        if needsTwoFactor {
                            focusedField = useRecoveryCode ? .recovery : .totp
                        } else {
                            submit()
                        }
                    }
                    .lrInputChrome()
            }

            if needsTwoFactor {
                twoFactorSection
                    .transition(.opacity.combined(with: .move(edge: .top)))
            }

            if let errorMessage, !errorMessage.isEmpty {
                HStack(alignment: .top, spacing: DesignTokens.Spacing.sm) {
                    Image(systemName: "xmark.octagon.fill")
                        .foregroundStyle(DesignTokens.danger)
                    Text(errorMessage)
                        .font(.footnote)
                        .foregroundStyle(DesignTokens.danger)
                        .monospacedDigit()
                }
                .padding(DesignTokens.Spacing.md)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(
                    DesignTokens.dangerSoft,
                    in: RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous)
                )
            }

            Button(action: submit) {
                HStack(spacing: DesignTokens.Spacing.sm) {
                    if isSubmitting {
                        ProgressView()
                            .controlSize(.small)
                            .tint(DesignTokens.textOnFill)
                    }
                    if rateLimitRemaining > 0 {
                        Text("请等待 \(rateLimitRemaining) 秒")
                            .fontWeight(.semibold)
                            .monospacedDigit()
                    } else {
                        Text(isSubmitting ? "正在登录…" : (needsTwoFactor ? "验证并登录" : "登录"))
                            .fontWeight(.semibold)
                    }
                }
                .foregroundStyle(DesignTokens.textOnFill)
                .frame(maxWidth: .infinity, minHeight: 42)
                .background(
                    canSubmit ? DesignTokens.brandFill : DesignTokens.brandFill.opacity(0.45),
                    in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                )
            }
            .buttonStyle(.plain)
            .disabled(!canSubmit)
            .keyboardShortcut(.return, modifiers: [])
        }
        .padding(DesignTokens.Spacing.xl)
        .lrCardChrome()
        .animation(.snappy(duration: 0.2), value: needsTwoFactor)
    }

    private var twoFactorSection: some View {
        VStack(alignment: .leading, spacing: DesignTokens.Spacing.sm) {
            HStack {
                Text(useRecoveryCode ? "一次性恢复码" : "6 位两步验证动态码")
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(DesignTokens.textSecondary)
                Spacer()
                Button(useRecoveryCode ? "改用 6 位动态码" : "使用恢复码") {
                    useRecoveryCode.toggle()
                    errorMessage = nil
                    if useRecoveryCode {
                        totpCode = ""
                        focusedField = .recovery
                    } else {
                        recoveryCode = ""
                        focusedField = .totp
                    }
                }
                .font(.caption.weight(.medium))
                .foregroundStyle(DesignTokens.brand)
                .buttonStyle(.plain)
            }

            if useRecoveryCode {
                TextField("XXXX-XXXX-XXXX", text: $recoveryCode)
                    .textFieldStyle(.plain)
                    .font(.body.monospaced())
                    .lrNoAutocapitalization()
                    .autocorrectionDisabled()
                    .focused($focusedField, equals: .recovery)
                    .submitLabel(.go)
                    .onSubmit(submit)
                    .lrInputChrome()
                Text("恢复码仅消耗本次，不会关闭两步验证。")
                    .font(.caption)
                    .foregroundStyle(DesignTokens.textTertiary)
            } else {
                TextField("123456", text: $totpCode)
                    .textFieldStyle(.plain)
                    .font(.title3.monospacedDigit())
                    .lrNumberKeyboard()
                    .textContentType(.oneTimeCode)
                    .focused($focusedField, equals: .totp)
                    .submitLabel(.go)
                    .onSubmit(submit)
                    .lrInputChrome()
            }
        }
    }

    private func submit() {
        guard canSubmit else { return }
        isSubmitting = true
        errorMessage = nil
        session.clearSessionExpiredNotice()

        Task {
            defer { isSubmitting = false }
            do {
                _ = try await session.login(
                    address: trimmedServer,
                    username: trimmedUsername,
                    password: password,
                    totpCode: needsTwoFactor && !useRecoveryCode ? totpCode : "",
                    recoveryCode: needsTwoFactor && useRecoveryCode ? recoveryCode : ""
                )
                password = ""
                totpCode = ""
                recoveryCode = ""
            } catch let apiError as APIError {
                handleAuthError(apiError)
            } catch {
                errorMessage = error.localizedDescription
            }
        }
    }

    private func handleAuthError(_ error: APIError) {
        switch error {
        case .totpRequired:
            needsTwoFactor = true
            useRecoveryCode = false
            totpCode = ""
            errorMessage = nil
            focusedField = .totp
        case .totpInvalid:
            needsTwoFactor = true
            if useRecoveryCode {
                recoveryCode = ""
                focusedField = .recovery
            } else {
                totpCode = ""
                focusedField = .totp
            }
            errorMessage = error.errorDescription
        case .rateLimited(let seconds, _):
            startRateLimitCountdown(seconds)
            errorMessage = error.errorDescription
        default:
            errorMessage = error.errorDescription
        }
    }

    private func startRateLimitCountdown(_ seconds: Int) {
        countdownTask?.cancel()
        rateLimitRemaining = max(1, seconds)
        countdownTask = Task {
            while rateLimitRemaining > 0 && !Task.isCancelled {
                try? await Task.sleep(for: .seconds(1))
                if !Task.isCancelled {
                    rateLimitRemaining = max(0, rateLimitRemaining - 1)
                }
            }
        }
    }
}
