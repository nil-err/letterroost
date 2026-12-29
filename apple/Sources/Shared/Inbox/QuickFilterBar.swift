import SwiftUI

@MainActor
public struct QuickFilterBar: View {
    let store: MailStore

    public init(store: MailStore) {
        self.store = store
    }

    private var isAllSelected: Bool {
        !store.filter.unreadOnly && !store.filter.attachmentsOnly && store.filter.box != .starred
    }

    public var body: some View {
        if store.filter.box == .drafts {
            HStack {
                Text("共 \(store.total) 篇草稿")
                    .font(.caption.weight(.medium))
                    .foregroundStyle(DesignTokens.textSecondary)
                    .monospacedDigit()
                Spacer()
            }
            .padding(.horizontal, DesignTokens.Spacing.lg)
            .padding(.vertical, 6)
            .background(DesignTokens.bgSurface)
        } else {
            ScrollView(.horizontal, showsIndicators: false) {
                HStack(spacing: DesignTokens.Spacing.sm) {
                    pill(title: "全部", icon: nil, selected: isAllSelected) {
                        store.resetQuickFilters()
                    }
                    if store.filter.box != .sent {
                        pill(
                            title: "未读",
                            icon: "envelope.badge",
                            selected: store.filter.unreadOnly
                        ) {
                            store.toggleUnreadQuickFilter()
                        }
                    }
                    pill(
                        title: "星标",
                        icon: "star.fill",
                        selected: store.filter.box == .starred
                    ) {
                        store.toggleStarredQuickFilter()
                    }
                    pill(
                        title: "有附件",
                        icon: "paperclip",
                        selected: store.filter.attachmentsOnly
                    ) {
                        store.toggleAttachmentsQuickFilter()
                    }
                }
                .padding(.horizontal, DesignTokens.Spacing.lg)
                .padding(.vertical, 6)
            }
            .background(DesignTokens.bgSurface)
        }
    }

    private func pill(title: String, icon: String?, selected: Bool, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            HStack(spacing: 4) {
                if let icon {
                    Image(systemName: icon)
                        .font(.caption2.weight(.semibold))
                }
                Text(title)
                    .font(.footnote.weight(selected ? .semibold : .medium))
            }
            .foregroundStyle(selected ? DesignTokens.brand : DesignTokens.textSecondary)
            .padding(.horizontal, 12)
            .frame(height: 30)
            .background(selected ? DesignTokens.brandSoft : DesignTokens.bgSubtle, in: Capsule())
            .overlay(
                Capsule().stroke(
                    selected ? DesignTokens.brand.opacity(0.35) : DesignTokens.borderSubtle,
                    lineWidth: 1
                )
            )
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        #if os(iOS)
        .frame(minHeight: 40)
        #endif
        .accessibilityAddTraits(selected ? .isSelected : [])
    }
}
