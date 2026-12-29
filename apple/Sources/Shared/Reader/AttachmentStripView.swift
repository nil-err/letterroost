import QuickLook
import SwiftUI

/// Native QuickLook attachment strip (iOS & macOS).
/// P1-6 fix: Delegates lifecycle to generation-guarded `QuickLookSessionController` so leaving
/// the reader or switching messages immediately bumps generation, cancels all in-flight downloads,
/// rotates `viewerSessionID`, and deletes the temp directory so late responses can NEVER recreate it.
@MainActor
public struct AttachmentStripView: View {
    let mail: MailItem
    let showAllAttachments: Bool
    let session: SessionCoordinator
    let onError: @MainActor (String) -> Void

    @State private var controller: QuickLookSessionController

    public init(
        mail: MailItem,
        showAllAttachments: Bool,
        session: SessionCoordinator,
        onError: @escaping @MainActor (String) -> Void
    ) {
        self.mail = mail
        self.showAllAttachments = showAllAttachments
        self.session = session
        self.onError = onError
        _controller = State(initialValue: QuickLookSessionController(store: session.quickLookStore))
    }

    private var visibleAttachments: [MailItem.Attachment] {
        let all = mail.attachments ?? []
        if showAllAttachments { return all }
        let nonInline = all.filter { $0.isInline != true }
        return nonInline.isEmpty ? all : nonInline
    }

    private var orderedPreviewURLs: [URL] {
        visibleAttachments.compactMap { controller.downloadedURLs[$0.id] }
    }

    public var body: some View {
        if !visibleAttachments.isEmpty {
            VStack(alignment: .leading, spacing: DesignTokens.Spacing.sm) {
                HStack(spacing: 6) {
                    Image(systemName: "paperclip")
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(DesignTokens.textSecondary)
                    Text("附件 · \(visibleAttachments.count)")
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(DesignTokens.textPrimary)
                        .monospacedDigit()
                }

                #if os(iOS)
                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: DesignTokens.Spacing.sm) {
                        ForEach(visibleAttachments) { file in
                            attachmentCard(file)
                                .frame(width: 215)
                        }
                    }
                }
                #else
                LazyVGrid(columns: [GridItem(.adaptive(minimum: 210, maximum: 260), spacing: 10)], spacing: 10) {
                    ForEach(visibleAttachments) { file in
                        attachmentCard(file)
                    }
                }
                #endif
            }
            .quickLookPreview($controller.previewURL, in: orderedPreviewURLs)
            .onChange(of: mail.id) { _, _ in
                controller.invalidateAndCleanup()
            }
            .onChange(of: session.sessionGen) { _, _ in
                controller.invalidateAndCleanup()
            }
            .onDisappear {
                controller.invalidateAndCleanup()
            }
        }
    }

    private func attachmentCard(_ file: MailItem.Attachment) -> some View {
        let icon = iconForAttachment(file)
        let isDownloading = controller.downloadingIDs.contains(file.id)
        let isReady = controller.downloadedURLs[file.id] != nil
        let shape = RoundedRectangle(cornerRadius: DesignTokens.Radius.card, style: .continuous)

        return Button {
            openAttachment(file)
        } label: {
            HStack(spacing: DesignTokens.Spacing.sm) {
                Image(systemName: icon.symbol)
                    .font(.title3)
                    .foregroundStyle(icon.color)
                    .frame(width: 34, height: 34)
                    .background(icon.color.opacity(0.12), in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous))

                VStack(alignment: .leading, spacing: 2) {
                    Text(file.filename.isEmpty ? "附件" : file.filename)
                        .font(.footnote.weight(.medium))
                        .foregroundStyle(DesignTokens.textPrimary)
                        .lineLimit(1)
                        .truncationMode(.middle)
                    Text(ByteCountFormatter.string(fromByteCount: file.size, countStyle: .file))
                        .font(.caption2)
                        .foregroundStyle(DesignTokens.textSecondary)
                        .monospacedDigit()
                }

                Spacer(minLength: 4)

                if isDownloading {
                    ProgressView().controlSize(.small)
                } else {
                    Image(systemName: isReady ? "checkmark.circle.fill" : "eye")
                        .font(.footnote)
                        .foregroundStyle(isReady ? DesignTokens.success : DesignTokens.textTertiary)
                }
            }
            .padding(.horizontal, 10)
            .padding(.vertical, 9)
            .background(DesignTokens.bgSurface, in: shape)
            .overlay(shape.stroke(DesignTokens.borderSubtle, lineWidth: 1))
        }
        .buttonStyle(.plain)
        .disabled(isDownloading)
    }

    private func openAttachment(_ file: MailItem.Attachment) {
        guard let capturedScope = session.currentScope else { return }
        let apiPath = mail.path + "/attachments/" + mailSegment(file.id)
        controller.openOrDownload(
            attachmentID: file.id,
            filename: file.filename,
            fetcher: { [session] in
                try await session.request(apiPath, expectedScope: capturedScope)
            },
            onError: onError
        )
    }

    private func iconForAttachment(_ file: MailItem.Attachment) -> (symbol: String, color: Color) {
        let ext = (file.filename as NSString).pathExtension.lowercased()
        let ct = (file.contentType ?? "").lowercased()
        if ext == "pdf" || ct.contains("pdf") {
            return ("doc.richtext", DesignTokens.danger)
        }
        if ct.hasPrefix("image/") || ["png", "jpg", "jpeg", "gif", "webp", "heic"].contains(ext) {
            return ("photo", DesignTokens.brand)
        }
        if ["xls", "xlsx", "csv", "numbers"].contains(ext) || ct.contains("spreadsheet") || ct.contains("csv") {
            return ("tablecells", DesignTokens.success)
        }
        if ["zip", "tar", "gz", "7z", "rar"].contains(ext) || ct.contains("zip") {
            return ("doc.zipper", DesignTokens.warning)
        }
        return ("doc.fill", DesignTokens.textSecondary)
    }
}
