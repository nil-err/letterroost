import SwiftUI

@MainActor
public struct SyncErrorBanner: View {
    let errorAccounts: [MailNavigation.Account]
    let isSyncing: Bool
    let onRetry: (MailNavigation.Account) -> Void
    let onOpenSettings: () -> Void

    @State private var collapsed = false

    public init(
        errorAccounts: [MailNavigation.Account],
        isSyncing: Bool,
        onRetry: @escaping (MailNavigation.Account) -> Void,
        onOpenSettings: @escaping () -> Void
    ) {
        self.errorAccounts = errorAccounts
        self.isSyncing = isSyncing
        self.onRetry = onRetry
        self.onOpenSettings = onOpenSettings
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: DesignTokens.Spacing.sm) {
            HStack(spacing: 6) {
                Image(systemName: "exclamationmark.triangle.fill")
                    .foregroundStyle(DesignTokens.danger)
                if errorAccounts.count == 1, let first = errorAccounts.first {
                    Text("\(first.label) · \(first.syncErrorBadge)")
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(DesignTokens.danger)
                        .lineLimit(1)
                } else {
                    Text("\(errorAccounts.count) 个邮箱同步异常")
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(DesignTokens.danger)
                        .monospacedDigit()
                }
                Spacer()
                Button(collapsed ? "展开" : "收起") {
                    withAnimation(.snappy(duration: 0.2)) { collapsed.toggle() }
                }
                .font(.caption.weight(.medium))
                .foregroundStyle(DesignTokens.brand)
                .buttonStyle(.borderless)
            }

            if !collapsed {
                ForEach(errorAccounts) { account in
                    VStack(alignment: .leading, spacing: 6) {
                        if errorAccounts.count > 1 {
                            Text("\(account.label) · \(account.syncErrorBadge)")
                                .font(.caption.weight(.semibold))
                                .foregroundStyle(DesignTokens.textPrimary)
                        }
                        Text(account.syncErrorSummary)
                            .font(.caption)
                            .foregroundStyle(DesignTokens.textSecondary)
                        HStack(spacing: DesignTokens.Spacing.sm) {
                            Button("立即重试", systemImage: "arrow.triangle.2.circlepath") {
                                onRetry(account)
                            }
                            .font(.caption.weight(.medium))
                            .buttonStyle(.bordered)
                            .controlSize(.small)
                            .disabled(isSyncing)

                            Button("查看设置", systemImage: "gearshape", action: onOpenSettings)
                                .font(.caption.weight(.medium))
                                .buttonStyle(.bordered)
                                .controlSize(.small)
                        }
                    }
                    if account.id != errorAccounts.last?.id {
                        Divider()
                    }
                }
            }
        }
        .padding(DesignTokens.Spacing.md)
        .background(
            DesignTokens.dangerSoft,
            in: RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous)
        )
        .overlay(
            RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous)
                .stroke(DesignTokens.danger.opacity(0.22), lineWidth: 1)
        )
    }
}
