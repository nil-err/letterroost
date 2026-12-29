import SwiftUI

public struct MailRowView: View {
    let item: MailItem
    let unified: Bool
    let isCompactDesktop: Bool

    public init(item: MailItem, unified: Bool, isCompactDesktop: Bool = false) {
        self.item = item
        self.unified = unified
        self.isCompactDesktop = isCompactDesktop
    }

    private var hasRemoteRemoveFailure: Bool {
        item.state == "REMOTE_REMOVE_FAILED" || !(item.remoteRemoveError ?? "").isEmpty
    }

    private var showMicroBadges: Bool {
        (unified && !item.accountName.isEmpty) || hasRemoteRemoveFailure || item.isInCollect
    }

    public var body: some View {
        HStack(alignment: .top, spacing: isCompactDesktop ? 8 : 10) {
            Circle()
                .fill(item.isRead ? Color.clear : DesignTokens.brand)
                .frame(width: 8, height: 8)
                .padding(.top, isCompactDesktop ? 12 : 15)
                .accessibilityLabel(item.isRead ? "已读" : "未读")

            AvatarCircleView(
                seedKey: item.avatarSeedKey,
                displayName: item.sender,
                size: isCompactDesktop ? 32 : 38
            )

            VStack(alignment: .leading, spacing: 3) {
                HStack(alignment: .firstTextBaseline, spacing: 4) {
                    Text(item.sender)
                        .font(isCompactDesktop
                              ? .system(size: 13.5, weight: item.isRead ? .medium : .semibold)
                              : .subheadline.weight(item.isRead ? .medium : .semibold))
                        .foregroundStyle(DesignTokens.textPrimary)
                        .lineLimit(1)

                    Spacer(minLength: 6)

                    HStack(spacing: 4) {
                        if item.isStarred {
                            Image(systemName: "star.fill")
                                .font(.system(size: 11))
                                .foregroundStyle(DesignTokens.Domain.starIcon)
                        }
                        if item.effectiveHasAttachments {
                            HStack(spacing: 2) {
                                Image(systemName: "paperclip")
                                    .font(.system(size: 11))
                                if let count = item.attachmentCount, count > 1 {
                                    Text("\(count)")
                                        .font(.caption2)
                                        .monospacedDigit()
                                }
                            }
                            .foregroundStyle(DesignTokens.textSecondary)
                        }
                        if let date = item.date {
                            Text(MailDateFormatting.listDate(date))
                                .font(isCompactDesktop ? .system(size: 11.5) : .caption)
                                .foregroundStyle(DesignTokens.textSecondary)
                                .monospacedDigit()
                                .fixedSize()
                        }
                    }
                }

                Text(item.title)
                    .font(isCompactDesktop
                          ? .system(size: 13, weight: item.isRead ? .regular : .semibold)
                          : .subheadline.weight(item.isRead ? .regular : .semibold))
                    .foregroundStyle(DesignTokens.textPrimary)
                    .lineLimit(1)

                if !item.snippet.isEmpty {
                    Text(item.snippet)
                        .font(isCompactDesktop ? .system(size: 12) : .footnote)
                        .foregroundStyle(DesignTokens.textSecondary)
                        .lineLimit(2)
                        .lineSpacing(1.5)
                }

                if showMicroBadges {
                    HStack(spacing: 6) {
                        if unified && !item.accountName.isEmpty {
                            HStack(spacing: 4) {
                                AccountColorDot(accountID: item.accountId, size: 6)
                                Text(item.accountName)
                                    .lineLimit(1)
                                if item.isWork {
                                    Text("工作")
                                        .fontWeight(.semibold)
                                        .foregroundStyle(DesignTokens.danger)
                                }
                            }
                            .font(.caption2.weight(.medium))
                            .foregroundStyle(DesignTokens.textSecondary)
                            .padding(.horizontal, 6)
                            .padding(.vertical, 2)
                            .background(DesignTokens.bgSubtle, in: Capsule())
                        }
                        if hasRemoteRemoveFailure {
                            Label("移出失败", systemImage: "exclamationmark.triangle.fill")
                                .font(.caption2.weight(.semibold))
                                .foregroundStyle(DesignTokens.warning)
                                .padding(.horizontal, 6)
                                .padding(.vertical, 2)
                                .background(DesignTokens.warningSoft, in: Capsule())
                        }
                        if item.isInCollect {
                            Image(systemName: "bookmark.fill")
                                .font(.system(size: 10))
                                .foregroundStyle(DesignTokens.Domain.collect)
                                .accessibilityLabel("已收藏")
                        }
                    }
                    .padding(.top, 2)
                }
            }
        }
        .padding(.vertical, isCompactDesktop ? 5 : 7)
        .contentShape(Rectangle())
    }
}

public struct DraftRowView: View {
    let item: MailDraftSummary
    let isCompactDesktop: Bool

    public init(item: MailDraftSummary, isCompactDesktop: Bool = false) {
        self.item = item
        self.isCompactDesktop = isCompactDesktop
    }

    private var previewText: String {
        let plain = item.textBody.trimmingCharacters(in: .whitespacesAndNewlines)
        if !plain.isEmpty { return plain }
        if item.hasRichHTML {
            let converted = HTMLToPlainText.convert(item.htmlBody)
            return converted.isEmpty ? "包含 HTML 排版 · 点击只读预览" : converted
        }
        return ""
    }

    public var body: some View {
        HStack(alignment: .top, spacing: isCompactDesktop ? 8 : 10) {
            ZStack {
                Circle()
                    .fill(item.hasRichHTML ? DesignTokens.Domain.aiSoft : DesignTokens.brandSoft)
                Image(systemName: item.hasRichHTML ? "doc.richtext" : "doc.text.fill")
                    .font(.system(size: isCompactDesktop ? 14 : 16, weight: .semibold))
                    .foregroundStyle(item.hasRichHTML ? DesignTokens.Domain.ai : DesignTokens.brand)
            }
            .frame(width: isCompactDesktop ? 32 : 38, height: isCompactDesktop ? 32 : 38)

            VStack(alignment: .leading, spacing: 3) {
                HStack(spacing: 5) {
                    Text(item.recipientSummary)
                        .font(isCompactDesktop ? .system(size: 13.5, weight: .semibold) : .subheadline.weight(.semibold))
                        .foregroundStyle(DesignTokens.textPrimary)
                        .lineLimit(1)
                    Spacer(minLength: 4)
                    if let updated = item.updatedDate {
                        Text(MailDateFormatting.listDate(updated))
                            .font(.caption)
                            .foregroundStyle(DesignTokens.textSecondary)
                            .monospacedDigit()
                    }
                }

                Text(item.title)
                    .font(isCompactDesktop ? .system(size: 13, weight: .medium) : .subheadline.weight(.medium))
                    .foregroundStyle(DesignTokens.textPrimary)
                    .lineLimit(1)

                if !previewText.isEmpty {
                    Text(previewText)
                        .font(isCompactDesktop ? .system(size: 12) : .footnote)
                        .foregroundStyle(DesignTokens.textSecondary)
                        .lineLimit(2)
                }

                HStack(spacing: 6) {
                    HStack(spacing: 4) {
                        AccountColorDot(accountID: item.accountId, size: 6)
                        Text(item.accountName.isEmpty ? item.accountEmail : item.accountName)
                            .lineLimit(1)
                    }
                    .font(.caption2.weight(.medium))
                    .foregroundStyle(DesignTokens.textSecondary)
                    .padding(.horizontal, 6)
                    .padding(.vertical, 2)
                    .background(DesignTokens.bgSubtle, in: Capsule())

                    if item.isAICreated {
                        Text("AI 草稿")
                            .font(.caption2.weight(.semibold))
                            .foregroundStyle(DesignTokens.Domain.ai)
                            .padding(.horizontal, 6)
                            .padding(.vertical, 2)
                            .background(DesignTokens.Domain.aiSoft, in: Capsule())
                    }
                    if item.isWork {
                        Text("工作邮箱")
                            .font(.caption2.weight(.semibold))
                            .foregroundStyle(DesignTokens.danger)
                            .padding(.horizontal, 6)
                            .padding(.vertical, 2)
                            .background(DesignTokens.dangerSoft, in: Capsule())
                    }
                    if item.hasRichHTML {
                        Text("HTML")
                            .font(.caption2.weight(.semibold))
                            .foregroundStyle(DesignTokens.textSecondary)
                            .padding(.horizontal, 6)
                            .padding(.vertical, 2)
                            .background(DesignTokens.bgSubtle, in: Capsule())
                    }
                    if let count = item.attachments?.count, count > 0 {
                        Label("\(count)", systemImage: "paperclip")
                            .font(.caption2)
                            .foregroundStyle(DesignTokens.textSecondary)
                            .monospacedDigit()
                    }
                }
                .padding(.top, 2)
            }
        }
        .padding(.vertical, isCompactDesktop ? 5 : 7)
        .contentShape(Rectangle())
    }
}
