import SwiftUI

/// Safe read-only preview for rich HTML drafts inside a Light Reading Paper card.
/// - P1-8 fix: Resets state on `draftSummary.id` switch, checks `draftSummary.id == requestedDraftID`
///   and `session.isCurrentScope` after fetch, and passes `loadedDraft.content_digest` into `MailDraftSeed`
///   so plain-text conversion never pairs an old previewed body with a mutated digest.
/// - P1-9 fix: Accepts `SessionCoordinator` directly so both inbox list and Composer draft drawer route here.
@MainActor
public struct RichDraftPreviewView: View {
    let session: SessionCoordinator
    let draftSummary: MailDraftSummary
    let onConvertToPlainText: (MailDraftSeed) -> Void
    let onOpenFullWeb: () -> Void

    @Environment(\.openURL) private var openURL
    @State private var loadedDraft: ComposeDraft?
    @State private var isLoading = true
    @State private var errorMessage: String?
    @State private var confirmConvert = false
    @State private var htmlHeight: CGFloat = 240
    @State private var isOverflowing = false
    @State private var externalLink: URL?

    private struct DraftEnvelope: Decodable, Sendable {
        let draft: ComposeDraft
    }

    public init(
        session: SessionCoordinator,
        draftSummary: MailDraftSummary,
        onConvertToPlainText: @escaping (MailDraftSeed) -> Void,
        onOpenFullWeb: @escaping () -> Void
    ) {
        self.session = session
        self.draftSummary = draftSummary
        self.onConvertToPlainText = onConvertToPlainText
        self.onOpenFullWeb = onOpenFullWeb
    }

    public init(
        store: MailStore,
        draftSummary: MailDraftSummary,
        onConvertToPlainText: @escaping (MailDraftSeed) -> Void,
        onOpenFullWeb: @escaping () -> Void
    ) {
        self.init(
            session: store.session,
            draftSummary: draftSummary,
            onConvertToPlainText: onConvertToPlainText,
            onOpenFullWeb: onOpenFullWeb
        )
    }

    private var activeHTML: String {
        if let loadedDraft, loadedDraft.id == draftSummary.id {
            return loadedDraft.html_body
        }
        return draftSummary.htmlBody
    }

    private var canConvertToPlainText: Bool {
        guard !isLoading,
              let loadedDraft,
              loadedDraft.id == draftSummary.id,
              !loadedDraft.content_digest.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            return false
        }
        return true
    }

    public var body: some View {
        ZStack {
            DesignTokens.bgCanvas.ignoresSafeArea()
            VStack(spacing: 0) {
                ScrollView {
                    VStack(alignment: .leading, spacing: DesignTokens.Spacing.lg) {
                        infoBanner
                        metadataCard
                        LightReadingPaperCard {
                            PlatformHTMLWebView(
                                html: activeHTML,
                                messageID: draftSummary.id,
                                attachments: [],
                                session: nil,
                                allowInlineScheme: false,
                                allowRemoteImages: false,
                                pageZoom: 1.0,
                                contentHeight: $htmlHeight,
                                isOverflowing: $isOverflowing,
                                externalLink: $externalLink
                            )
                            .id("\(draftSummary.id)-\(activeHTML.hashValue)")
                            .frame(height: htmlHeight)
                            .frame(maxWidth: .infinity)
                        }
                        if let errorMessage, !errorMessage.isEmpty {
                            HStack(spacing: DesignTokens.Spacing.sm) {
                                Image(systemName: "exclamationmark.triangle.fill")
                                    .foregroundStyle(DesignTokens.danger)
                                Text(errorMessage)
                                    .font(.footnote)
                                    .foregroundStyle(DesignTokens.danger)
                                Spacer()
                                Button("重试") {
                                    Task { await loadFullDraft(for: draftSummary.id) }
                                }
                                .font(.caption.weight(.semibold))
                                .buttonStyle(.bordered)
                                .controlSize(.small)
                            }
                        }
                    }
                    .padding(DesignTokens.Spacing.lg)
                    .frame(maxWidth: 860, alignment: .leading)
                    .frame(maxWidth: .infinity, alignment: .center)
                }

                Divider()

                actionBar
            }
        }
        .overlay(alignment: .top) {
            TopProgressBar(isActive: isLoading)
        }
        .navigationTitle("富文本草稿预览")
        .lrInlineNavigationTitle()
        .task(id: draftSummary.id) {
            await loadFullDraft(for: draftSummary.id)
        }
        .confirmationDialog("转为纯文本在此继续编辑？", isPresented: $confirmConvert, titleVisibility: .visible) {
            Button("转为纯文本编辑", role: .destructive) {
                convertAndEdit()
            }
            Button("取消", role: .cancel) {}
        } message: {
            Text("对象：《\(draftSummary.title)》。将保留邮件文字内容并移除 HTML 排版样式，保存草稿后生效。收件人与附件保留。")
        }
        .alert(
            "打开外部链接？",
            isPresented: Binding(get: { externalLink != nil }, set: { if !$0 { externalLink = nil } }),
            presenting: externalLink
        ) { url in
            Button("打开") { openURL(url) }
            Button("取消", role: .cancel) {}
        } message: { url in
            Text(verbatim: url.absoluteString)
        }
    }

    private var infoBanner: some View {
        HStack(alignment: .top, spacing: DesignTokens.Spacing.sm) {
            Image(systemName: "info.circle.fill")
                .foregroundStyle(DesignTokens.info)
            Text("此草稿包含 HTML 富文本排版。原生端提供只读阅读纸预览，可转为纯文本继续编辑或前往完整网页版保留原格式编辑。")
                .font(.footnote)
                .foregroundStyle(DesignTokens.textPrimary)
        }
        .padding(DesignTokens.Spacing.md)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(
            DesignTokens.infoSoft,
            in: RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous)
        )
    }

    private var metadataCard: some View {
        let matchedLoaded = loadedDraft?.id == draftSummary.id ? loadedDraft : nil
        return VStack(alignment: .leading, spacing: DesignTokens.Spacing.sm) {
            HStack(spacing: 6) {
                Text(matchedLoaded?.subject.isEmpty == false ? (matchedLoaded?.subject ?? draftSummary.title) : draftSummary.title)
                    .font(.headline)
                    .foregroundStyle(DesignTokens.textPrimary)
                Spacer()
                if draftSummary.isAICreated {
                    Text("AI 草稿")
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(DesignTokens.Domain.ai)
                        .padding(.horizontal, 6)
                        .padding(.vertical, 2)
                        .background(DesignTokens.Domain.aiSoft, in: Capsule())
                }
                if draftSummary.isWork {
                    Text("工作邮箱")
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(DesignTokens.danger)
                        .padding(.horizontal, 6)
                        .padding(.vertical, 2)
                        .background(DesignTokens.dangerSoft, in: Capsule())
                }
            }
            metaLine("发件账号", draftSummary.accountName.isEmpty ? draftSummary.accountEmail : "\(draftSummary.accountName) (\(draftSummary.accountEmail))")
            metaLine("收件人", draftSummary.recipientSummary)
            if let attachments = matchedLoaded?.attachments, !attachments.isEmpty {
                metaLine("附件", attachments.map { "\($0.filename) (\(ByteCountFormatter.string(fromByteCount: $0.size, countStyle: .file)))" }.joined(separator: "、"))
            }
        }
        .padding(DesignTokens.Spacing.md)
        .lrCardChrome()
    }

    private func metaLine(_ label: String, _ value: String) -> some View {
        HStack(alignment: .top, spacing: DesignTokens.Spacing.sm) {
            Text(label)
                .font(.caption.weight(.medium))
                .foregroundStyle(DesignTokens.textTertiary)
                .frame(width: 54, alignment: .leading)
            Text(value)
                .font(.caption)
                .foregroundStyle(DesignTokens.textPrimary)
                .textSelection(.enabled)
            Spacer(minLength: 0)
        }
    }

    private var actionBar: some View {
        HStack(spacing: DesignTokens.Spacing.md) {
            Button {
                confirmConvert = true
            } label: {
                Text(isLoading ? "正在核验草稿…" : "转为纯文本在此继续编辑")
                    .font(.subheadline.weight(.semibold))
                    .foregroundStyle(canConvertToPlainText ? DesignTokens.textPrimary : DesignTokens.textTertiary)
                    .frame(maxWidth: .infinity, minHeight: 40)
                    .background(
                        DesignTokens.bgSurface,
                        in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                    )
                    .overlay(
                        RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                            .stroke(DesignTokens.borderStrong, lineWidth: 1)
                    )
            }
            .buttonStyle(.plain)
            .disabled(!canConvertToPlainText)

            Button(action: onOpenFullWeb) {
                Text("在完整网页版中编辑")
                    .font(.subheadline.weight(.semibold))
                    .foregroundStyle(DesignTokens.textOnFill)
                    .frame(maxWidth: .infinity, minHeight: 40)
                    .background(
                        DesignTokens.brandFill,
                        in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                    )
            }
            .buttonStyle(.plain)
        }
        .padding(.horizontal, DesignTokens.Spacing.lg)
        .padding(.vertical, DesignTokens.Spacing.md)
        .background(DesignTokens.bgElevated)
    }

    private func loadFullDraft(for requestedID: String) async {
        // P1-8: Immediately clear stale state when switching drafts.
        loadedDraft = nil
        errorMessage = nil
        htmlHeight = 240
        isOverflowing = false
        isLoading = true
        let capturedScope = session.currentScope
        defer {
            if draftSummary.id == requestedID {
                isLoading = false
            }
        }
        do {
            let data = try await session.request("/api/drafts/" + mailSegment(requestedID), expectedScope: capturedScope)
            guard !Task.isCancelled,
                  draftSummary.id == requestedID,
                  let capturedScope,
                  session.isCurrentScope(capturedScope) else {
                return
            }
            let decoded = try JSONDecoder().decode(DraftEnvelope.self, from: data)
            guard decoded.draft.id == requestedID else { return }
            loadedDraft = decoded.draft
        } catch let apiError as APIError where apiError == .cancelled {
            return
        } catch is CancellationError {
            return
        } catch {
            if !Task.isCancelled && draftSummary.id == requestedID {
                errorMessage = error.localizedDescription
            }
        }
    }

    private func convertAndEdit() {
        guard let current = loadedDraft,
              current.id == draftSummary.id,
              !current.content_digest.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            errorMessage = "尚未获取到最新草稿摘要，请稍候重试。"
            return
        }
        let plainBody: String
        let existingText = current.text_body.trimmingCharacters(in: .whitespacesAndNewlines)
        if !existingText.isEmpty {
            plainBody = existingText
        } else {
            plainBody = HTMLToPlainText.convert(current.html_body)
        }
        let seed = MailDraftSeed(
            account: current.account_id,
            initialDraftId: current.id,
            body: plainBody,
            forceConvertHTMLToPlainText: true,
            expectedDraftDigest: current.content_digest
        )
        onConvertToPlainText(seed)
    }
}
