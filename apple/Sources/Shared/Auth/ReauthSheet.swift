import SwiftUI

/// 10-minute high-privilege re-authentication sheet triggered on `403 reauth_required`.
/// Preserves current session and form drafts; on success automatically replays the blocked operation.
@MainActor
public struct ReauthSheet: View {
    let session: SessionCoordinator
    let request: PendingReauthRequest

    @State private var password = ""
    @State private var isSubmitting = false
    @State private var errorMessage: String?
    @State private var rateLimitRemaining = 0
    @State private var countdownTask: Task<Void, Never>?
    @FocusState private var passwordFocused: Bool

    public init(session: SessionCoordinator, request: PendingReauthRequest) {
        self.session = session
        self.request = request
    }

    private var canSubmit: Bool {
        !isSubmitting && rateLimitRemaining == 0 && !password.isEmpty
    }

    public var body: some View {
        NavigationStack {
            ZStack {
                DesignTokens.bgCanvas.ignoresSafeArea()
                VStack(alignment: .leading, spacing: DesignTokens.Spacing.lg) {
                    HStack(spacing: DesignTokens.Spacing.md) {
                        Image(systemName: "lock.shield.fill")
                            .font(.title2)
                            .foregroundStyle(DesignTokens.brand)
                            .frame(width: 44, height: 44)
                            .background(
                                DesignTokens.brandSoft,
                                in: RoundedRectangle(cornerRadius: DesignTokens.Radius.card, style: .continuous)
                            )
                        VStack(alignment: .leading, spacing: 4) {
                            Text("验证账户密码")
                                .font(.headline)
                                .foregroundStyle(DesignTokens.textPrimary)
                            Text(request.reason)
                                .font(.footnote)
                                .foregroundStyle(DesignTokens.textSecondary)
                        }
                    }

                    VStack(alignment: .leading, spacing: 6) {
                        Text("当前账户密码")
                            .font(.footnote.weight(.semibold))
                            .foregroundStyle(DesignTokens.textSecondary)
                        SecureField("请输入登录密码", text: $password)
                            .textFieldStyle(.plain)
                            .textContentType(.password)
                            .focused($passwordFocused)
                            .submitLabel(.done)
                            .onSubmit(submit)
                            .lrInputChrome()
                        Text("验证通过后 \(request.windowSeconds / 60) 分钟内无需重复输入。")
                            .font(.caption)
                            .foregroundStyle(DesignTokens.textTertiary)
                            .monospacedDigit()
                    }

                    if let errorMessage, !errorMessage.isEmpty {
                        HStack(spacing: DesignTokens.Spacing.sm) {
                            Image(systemName: "exclamationmark.triangle.fill")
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
                                Text(isSubmitting ? "正在验证…" : "确认并继续")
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

                    Spacer(minLength: 0)
                }
                .padding(DesignTokens.Spacing.xl)
            }
            .navigationTitle("安全复验")
            .lrInlineNavigationTitle()
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("取消") {
                        session.finishReauthPrompt(requestID: request.id, succeeded: false)
                    }
                    .disabled(isSubmitting)
                }
            }
        }
        #if os(macOS)
        .frame(minWidth: 400, minHeight: 300)
        #endif
        .interactiveDismissDisabled(isSubmitting)
        .onAppear { passwordFocused = true }
        .onDisappear {
            countdownTask?.cancel()
            // P1-4 safeguard: if dismissed externally (window close / swipe / parent teardown),
            // resume continuation strictly by request ID so newer prompts are unaffected.
            session.finishReauthPrompt(requestID: request.id, succeeded: false)
        }
    }

    private func submit() {
        guard canSubmit else { return }
        isSubmitting = true
        errorMessage = nil
        Task {
            defer { isSubmitting = false }
            do {
                _ = try await session.reauthenticate(password: password, expectedScope: request.scope)
                password = ""
                session.finishReauthPrompt(requestID: request.id, succeeded: true)
            } catch let apiError as APIError {
                switch apiError {
                case .rateLimited(let seconds, _):
                    startCountdown(seconds)
                    errorMessage = apiError.errorDescription
                default:
                    errorMessage = apiError.errorDescription
                }
            } catch {
                errorMessage = error.localizedDescription
            }
        }
    }

    private func startCountdown(_ seconds: Int) {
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
