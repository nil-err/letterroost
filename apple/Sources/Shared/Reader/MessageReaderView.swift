import SwiftUI
import UniformTypeIdentifiers

public struct RawEmailDownload: FileDocument {
    public static let readableContentTypes: [UTType] = [.data]
    public let data: Data

    public init(data: Data) { self.data = data }

    public init(configuration: ReadConfiguration) throws {
        guard let bytes = configuration.file.regularFileContents else {
            throw CocoaError(.fileReadCorruptFile)
        }
        self.data = bytes
    }

    public func fileWrapper(configuration: WriteConfiguration) throws -> FileWrapper {
        FileWrapper(regularFileWithContents: data)
    }
}

/// Full cross-platform message reader:
/// - Instant preview from list metadata + silent optimistic mark-read (zero centered spinner overlay!)
/// - Light Reading Paper card for HTML (`#FFFFFF`/`#101828`, `14pt .continuous`, `24,000pt` cap, `lr-inline://`)
/// - Plain-text mode removes white paper card and follows Soft Charcoal / Light appearance
/// - Native QuickLook attachment strip with zero-residue cleanup
@MainActor
public struct MessageReaderView: View {
    let store: MailStore
    let preferences: AppPreferences
    let messageID: String
    let onSelectRelated: ((String) -> Void)?
    let onComposeSeed: ((MailDraftSeed) -> Void)?
    let onArchived: (() -> Void)?

    @Environment(\.openURL) private var openURL
    @State private var item: MailItem?
    @State private var isLoading = true
    @State private var failure: String?
    @State private var showPlainText = false
    @State private var allowRemoteImages = false
    @State private var isOverflowingHTML = false
    @State private var htmlHeight: CGFloat = 240
    @State private var pageZoom: CGFloat = 1.0
    @State private var headerExpanded = false
    @State private var externalLink: URL?
    @State private var confirmArchive = false
    @State private var showForwardWarning = false
    @State private var exportRaw: RawEmailDownload?
    @State private var exportFileName = "邮件.eml"
    @State private var showFileExporter = false
    @State private var localComposeSeed: MailDraftSeed?

    public init(
        store: MailStore,
        preferences: AppPreferences,
        messageID: String,
        onSelectRelated: ((String) -> Void)? = nil,
        onComposeSeed: ((MailDraftSeed) -> Void)? = nil,
        onArchived: (() -> Void)? = nil
    ) {
        self.store = store
        self.preferences = preferences
        self.messageID = messageID
        self.onSelectRelated = onSelectRelated
        self.onComposeSeed = onComposeSeed
        self.onArchived = onArchived
    }

    private var displayItem: MailItem? {
        item ?? store.rows.first(where: { $0.id == messageID })
    }

    public var body: some View {
        ZStack {
            DesignTokens.bgCanvas.ignoresSafeArea()
            if let mail = displayItem {
                readerBody(mail)
                    .toolbar { readerToolbar(mail) }
                    .confirmationDialog("归档并移出线上收件箱？", isPresented: $confirmArchive, titleVisibility: .visible) {
                        Button("归档并移出线上收件箱", role: .destructive) { performArchive(mail) }
                        Button("取消", role: .cancel) {}
                    } message: {
                        Text(archiveConfirmationText(mail))
                    }
                    .confirmationDialog("转发仅包含文字，原附件不会自动附加。", isPresented: $showForwardWarning, titleVisibility: .visible) {
                        Button("继续转发") { triggerReply(mail, mode: "forward") }
                        Button("取消", role: .cancel) {}
                    }
            } else if isLoading {
                ProgressView("正在读取邮件…")
                    .foregroundStyle(DesignTokens.textSecondary)
            } else {
                ContentUnavailableView {
                    Label("无法打开邮件", systemImage: "envelope.badge")
                } description: {
                    Text(failure ?? "请检查网络连接后重试。")
                } actions: {
                    Button("重试") { Task { await loadMessage() } }
                        .buttonStyle(.borderedProminent)
                        .tint(DesignTokens.brandFill)
                }
            }
        }
        .overlay(alignment: .top) {
            TopProgressBar(isActive: isLoading && displayItem != nil)
        }
        .navigationTitle(displayItem?.accountName.isEmpty == false ? (displayItem?.accountName ?? "邮件") : "邮件")
        .lrInlineNavigationTitle()
        .task(id: messageID) {
            await loadMessage()
        }
        .sheet(item: $localComposeSeed, onDismiss: { Task { await store.refresh() } }) { seed in
            ComposerView(session: store.session, seed: seed)
                .lrSecurityOverlay()
        }
        .fileExporter(
            isPresented: $showFileExporter,
            document: exportRaw,
            contentType: .data,
            defaultFilename: exportFileName
        ) { result in
            exportRaw = nil
            if case .failure = result {
                failure = "未能保存原件文件。"
            }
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
        .alert(
            "操作未完成",
            isPresented: Binding(get: { failure != nil && displayItem != nil }, set: { if !$0 { failure = nil } })
        ) {
            Button("好", role: .cancel) {}
        } message: {
            Text(failure ?? "")
        }
    }

    private func readerBody(_ mail: MailItem) -> some View {
        let rawHTML = mail.sanitizedHtml ?? ""
        let hasHTML = !rawHTML.isEmpty
        let hasText = !(mail.textBody ?? "").isEmpty
        let rewrittenHTML = hasHTML ? InlineImagePolicy.rewriteInlineImageSources(in: rawHTML, for: mail) : ""

        return ScrollView {
            VStack(alignment: .leading, spacing: DesignTokens.Spacing.lg) {
                // Subject & work badge header
                VStack(alignment: .leading, spacing: DesignTokens.Spacing.sm) {
                    HStack(alignment: .top, spacing: DesignTokens.Spacing.sm) {
                        Text(mail.title)
                            .font(.title3.weight(.bold))
                            .foregroundStyle(DesignTokens.textPrimary)
                            .textSelection(.enabled)
                        Spacer(minLength: 4)
                        if mail.isWork {
                            Label("工作邮箱", systemImage: "briefcase.fill")
                                .font(.caption2.weight(.semibold))
                                .foregroundStyle(DesignTokens.danger)
                                .padding(.horizontal, 8)
                                .padding(.vertical, 4)
                                .background(DesignTokens.dangerSoft, in: Capsule())
                        }
                    }
                    archiveStatusStrip(mail)
                }

                // Collapsible sender metadata card
                headerCard(mail)

                if let warning = mail.parseWarning, !warning.isEmpty {
                    Label("解析提示：\(warning)", systemImage: "info.circle.fill")
                        .font(.footnote)
                        .foregroundStyle(DesignTokens.warning)
                        .padding(DesignTokens.Spacing.md)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .background(
                            DesignTokens.warningSoft,
                            in: RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous)
                        )
                }

                // View mode + remote images + desktop zoom bar
                if hasHTML {
                    controlsStrip(hasText: hasText, hasRemoteImages: HTMLTemplateBuilder.containsRemoteImages(rawHTML))
                }

                // Main content area: Light Reading Paper for HTML; native themed text for Plain Text
                if hasHTML && !showPlainText {
                    VStack(alignment: .leading, spacing: DesignTokens.Spacing.sm) {
                        if isOverflowingHTML {
                            Label("邮件内容极长，可在卡片内独立滚动阅读", systemImage: "arrow.up.and.down.text.horizontal")
                                .font(.caption)
                                .foregroundStyle(DesignTokens.textSecondary)
                        }
                        #if os(macOS)
                        LightReadingPaperCard(horizontalPadding: 20, verticalPadding: 18) {
                            PlatformHTMLWebView(
                                html: rewrittenHTML,
                                messageID: mail.id,
                                attachments: mail.attachments ?? [],
                                session: store.session,
                                allowInlineScheme: true,
                                allowRemoteImages: allowRemoteImages,
                                pageZoom: pageZoom,
                                contentHeight: $htmlHeight,
                                isOverflowing: $isOverflowingHTML,
                                externalLink: $externalLink
                            )
                            .id("\(mail.id)-\(allowRemoteImages)")
                            .frame(height: htmlHeight)
                            .frame(maxWidth: .infinity)
                        }
                        #else
                        LightReadingPaperCard(horizontalPadding: 16, verticalPadding: 14) {
                            PlatformHTMLWebView(
                                html: rewrittenHTML,
                                messageID: mail.id,
                                attachments: mail.attachments ?? [],
                                session: store.session,
                                allowInlineScheme: true,
                                allowRemoteImages: allowRemoteImages,
                                pageZoom: 1.0,
                                contentHeight: $htmlHeight,
                                isOverflowing: $isOverflowingHTML,
                                externalLink: $externalLink
                            )
                            .id("\(mail.id)-\(allowRemoteImages)")
                            .frame(height: htmlHeight)
                            .frame(maxWidth: .infinity)
                        }
                        #endif
                    }
                } else if let text = mail.textBody, !text.isEmpty {
                    Text(verbatim: text)
                        .font(.body)
                        .foregroundStyle(DesignTokens.textPrimary)
                        .lineSpacing(5)
                        .textSelection(.enabled)
                        .padding(DesignTokens.Spacing.lg)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .lrCardChrome()
                } else if isLoading {
                    RoundedRectangle(cornerRadius: DesignTokens.Radius.card, style: .continuous)
                        .fill(DesignTokens.bgSubtle)
                        .frame(height: 160)
                } else {
                    Text("（无正文）")
                        .font(.body)
                        .foregroundStyle(DesignTokens.textSecondary)
                }

                // Native QuickLook attachments
                AttachmentStripView(
                    mail: mail,
                    showAllAttachments: showPlainText || !hasHTML,
                    session: store.session,
                    onError: { failure = $0 }
                )

                // Thread messages
                threadSection(mail)
            }
            .padding(DesignTokens.Spacing.lg)
            .frame(maxWidth: 860, alignment: .leading)
            .frame(maxWidth: .infinity, alignment: .center)
        }
    }

    @ViewBuilder
    private func archiveStatusStrip(_ mail: MailItem) -> some View {
        if mail.state == "ARCHIVE_REQUESTED" || mail.state == "REMOTE_REMOVING" {
            Label("正在移出线上收件箱（本地归档原件保留完好）", systemImage: "clock")
                .font(.caption)
                .foregroundStyle(DesignTokens.textSecondary)
        } else if mail.state == "REMOTE_REMOVE_FAILED" || !(mail.remoteRemoveError ?? "").isEmpty {
            let reason = (mail.remoteRemoveError ?? "").isEmpty
                ? "移出线上收件箱失败，可重试或前往网页版查看。"
                : "移出线上失败：\(mail.remoteRemoveError ?? "")"
            Label(reason, systemImage: "exclamationmark.triangle.fill")
                .font(.caption)
                .foregroundStyle(DesignTokens.warning)
        }
    }

    private func headerCard(_ mail: MailItem) -> some View {
        VStack(alignment: .leading, spacing: 0) {
            DisclosureGroup(isExpanded: $headerExpanded) {
                VStack(alignment: .leading, spacing: 6) {
                    Divider().padding(.vertical, 6)
                    metadataRow("发件人", mail.fromText)
                    metadataRow("收件人", mail.toText)
                    if let cc = mail.cc, !cc.isEmpty {
                        metadataRow("抄送", cc.map(\.formatted).joined(separator: ", "))
                    }
                    metadataRow("邮箱", mail.accountName.isEmpty ? (mail.accountEmail ?? mail.accountId) : mail.accountName)
                    if let date = mail.date {
                        metadataRow("时间", MailDateFormatting.fullDateTime(date))
                    }
                }
                .textSelection(.enabled)
            } label: {
                HStack(spacing: DesignTokens.Spacing.md) {
                    AvatarCircleView(seedKey: mail.avatarSeedKey, displayName: mail.sender, size: 42)
                    VStack(alignment: .leading, spacing: 3) {
                        Text(mail.sender)
                            .font(.subheadline.weight(.semibold))
                            .foregroundStyle(DesignTokens.textPrimary)
                            .lineLimit(1)
                        if let addr = mail.from?.first?.address, addr != mail.sender {
                            Text(addr)
                                .font(.caption)
                                .foregroundStyle(DesignTokens.textSecondary)
                                .lineLimit(1)
                        }
                        if let date = mail.date {
                            Text(MailDateFormatting.fullDateTime(date))
                                .font(.caption)
                                .foregroundStyle(DesignTokens.textTertiary)
                                .monospacedDigit()
                        }
                    }
                    Spacer()
                }
            }
            .tint(DesignTokens.textSecondary)
        }
        .padding(DesignTokens.Spacing.md)
        .lrCardChrome()
    }

    private func metadataRow(_ label: String, _ value: String) -> some View {
        HStack(alignment: .top, spacing: DesignTokens.Spacing.sm) {
            Text(label)
                .font(.caption.weight(.medium))
                .foregroundStyle(DesignTokens.textTertiary)
                .frame(width: 44, alignment: .leading)
            Text(value)
                .font(.caption)
                .foregroundStyle(DesignTokens.textPrimary)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    @ViewBuilder
    private func controlsStrip(hasText: Bool, hasRemoteImages: Bool) -> some View {
        VStack(alignment: .leading, spacing: DesignTokens.Spacing.sm) {
            HStack(spacing: DesignTokens.Spacing.md) {
                if hasText {
                    Picker("正文视图", selection: $showPlainText) {
                        Text("排版视图").tag(false)
                        Text("纯文本").tag(true)
                    }
                    .pickerStyle(.segmented)
                    .frame(maxWidth: 220)
                }
                Spacer()
                #if os(macOS)
                if !showPlainText {
                    HStack(spacing: 4) {
                        Button("A-") { pageZoom = max(0.75, pageZoom - 0.1) }
                        Button("\(Int((pageZoom * 100).rounded()))%") { pageZoom = 1.0 }
                            .monospacedDigit()
                        Button("A+") { pageZoom = min(1.8, pageZoom + 0.1) }
                    }
                    .font(.caption.weight(.medium))
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                }
                #endif
            }

            if !showPlainText && hasRemoteImages && !allowRemoteImages {
                HStack(spacing: DesignTokens.Spacing.sm) {
                    Image(systemName: "shield.lefthalf.filled")
                        .foregroundStyle(DesignTokens.info)
                    Text("已拦截远程图片以防追踪")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textSecondary)
                    Spacer()
                    Button("加载图片") {
                        allowRemoteImages = true
                    }
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(DesignTokens.brand)
                    .buttonStyle(.plain)
                }
                .padding(.horizontal, DesignTokens.Spacing.md)
                .padding(.vertical, 8)
                .background(
                    DesignTokens.infoSoft,
                    in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                )
            }
        }
    }

    @ViewBuilder
    private func threadSection(_ mail: MailItem) -> some View {
        let others = (mail.thread ?? []).filter { $0.id != mail.id }
        if !others.isEmpty {
            VStack(alignment: .leading, spacing: DesignTokens.Spacing.sm) {
                Text("同一会话 · \(others.count + 1) 封")
                    .font(.subheadline.weight(.semibold))
                    .foregroundStyle(DesignTokens.textPrimary)
                    .monospacedDigit()

                VStack(spacing: 0) {
                    ForEach(Array(others.enumerated()), id: \.element.id) { index, entry in
                        threadRow(entry)
                        if index < others.count - 1 {
                            Divider()
                        }
                    }
                }
                .lrCardChrome()
            }
        }
    }

    @ViewBuilder
    private func threadRow(_ entry: MailItem.ThreadEntry) -> some View {
        let labelView = VStack(alignment: .leading, spacing: 4) {
            HStack {
                Text(entry.fromText)
                    .font(.subheadline.weight(entry.isRead == false ? .semibold : .medium))
                    .foregroundStyle(DesignTokens.textPrimary)
                    .lineLimit(1)
                Spacer()
                if let date = entry.date {
                    Text(MailDateFormatting.listDate(date))
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textSecondary)
                        .monospacedDigit()
                }
            }
            if !entry.snippet.isEmpty {
                Text(entry.snippet)
                    .font(.footnote)
                    .foregroundStyle(DesignTokens.textSecondary)
                    .lineLimit(2)
            }
        }
        .padding(DesignTokens.Spacing.md)
        .frame(maxWidth: .infinity, alignment: .leading)
        .contentShape(Rectangle())

        if let onSelectRelated {
            Button { onSelectRelated(entry.id) } label: { labelView }
                .buttonStyle(.plain)
        } else {
            NavigationLink(value: entry.id) { labelView }
                .buttonStyle(.plain)
        }
    }

    @ToolbarContentBuilder
    private func readerToolbar(_ mail: MailItem) -> some ToolbarContent {
        #if os(iOS)
        ToolbarItem(placement: .topBarTrailing) {
            Button { toggleStar(mail) } label: {
                Image(systemName: mail.isStarred ? "star.fill" : "star")
                    .foregroundStyle(mail.isStarred ? DesignTokens.Domain.starIcon : DesignTokens.brand)
            }
            .accessibilityLabel(mail.isStarred ? "取消星标" : "加星标")
        }
        ToolbarItemGroup(placement: .bottomBar) {
            Button { triggerReply(mail, mode: "reply") } label: {
                Label("回复", systemImage: "arrowshape.turn.up.left")
            }
            Spacer()
            Button { triggerReply(mail, mode: "reply_all") } label: {
                Label("全部回复", systemImage: "arrowshape.turn.up.left.2")
            }
            Spacer()
            Button {
                if mail.attachments?.isEmpty == false { showForwardWarning = true }
                else { triggerReply(mail, mode: "forward") }
            } label: {
                Label("转发", systemImage: "arrowshape.turn.up.right")
            }
            Spacer()
            folderMenu(mail)
            Spacer()
            moreMenu(mail)
        }
        #else
        ToolbarItemGroup(placement: .primaryAction) {
            Button { triggerReply(mail, mode: "reply") } label: {
                Label("回复", systemImage: "arrowshape.turn.up.left")
            }
            .help("回复 (⌘R)")

            Button { triggerReply(mail, mode: "reply_all") } label: {
                Label("全部回复", systemImage: "arrowshape.turn.up.left.2")
            }
            .help("全部回复 (⌘⇧R)")

            Button {
                if mail.attachments?.isEmpty == false { showForwardWarning = true }
                else { triggerReply(mail, mode: "forward") }
            } label: {
                Label("转发", systemImage: "arrowshape.turn.up.right")
            }
            .help("转发 (⌘⇧F)")

            Button { toggleStar(mail) } label: {
                Image(systemName: mail.isStarred ? "star.fill" : "star")
                    .foregroundStyle(mail.isStarred ? DesignTokens.Domain.starIcon : DesignTokens.brand)
            }
            .help(mail.isStarred ? "取消星标 (⌘⇧L)" : "加星标 (⌘⇧L)")

            folderMenu(mail)
            moreMenu(mail)
        }
        #endif
    }

    private func folderMenu(_ mail: MailItem) -> some View {
        let folders = (store.nav?.folders ?? []).filter { $0.kind == "collection" }
        return Menu {
            Button(mail.isInCollect ? "移出 Collect" : "收藏到 Collect", systemImage: mail.isInCollect ? "bookmark.slash" : "bookmark") {
                Task {
                    do {
                        item = try await store.toggleCollect(mail)
                        await loadMessage(markRead: false)
                    } catch { failure = error.localizedDescription }
                }
            }
            if !folders.isEmpty {
                Divider()
                ForEach(folders) { folder in
                    let included = mail.folders?.contains(where: { $0.id == folder.id }) == true
                    Button(
                        included ? "移除副本 · \(folder.path)" : "复制到 · \(folder.path)",
                        systemImage: included ? "minus.circle" : "folder"
                    ) {
                        Task {
                            do {
                                if included {
                                    _ = try await store.session.request(mail.path + "/folders/" + mailSegment(folder.id), method: "DELETE")
                                } else {
                                    _ = try await store.session.writeJSON(mail.path + "/folders", ["folder_path": folder.path])
                                }
                                await store.refresh()
                                await loadMessage(markRead: false)
                            } catch { failure = error.localizedDescription }
                        }
                    }
                }
            }
        } label: {
            Label("文件夹", systemImage: "folder")
        }
    }

    private func moreMenu(_ mail: MailItem) -> some View {
        Menu {
            Button(mail.isRead ? "标为未读" : "标为已读", systemImage: mail.isRead ? "envelope.badge" : "envelope.open") {
                Task {
                    do { item = try await store.setFlag(mail, read: !mail.isRead) }
                    catch { failure = error.localizedDescription }
                }
            }
            Button("保存邮件原件 (.eml)", systemImage: "arrow.down.doc") {
                downloadRawEML(mail)
            }
            if mail.canArchive {
                Divider()
                Button(role: .destructive) { confirmArchive = true } label: {
                    Label("归档并移出线上收件箱", systemImage: "archivebox")
                }
            }
        } label: {
            Label("更多", systemImage: "ellipsis.circle")
        }
    }

    // MARK: - Actions

    private func loadMessage(markRead: Bool = true) async {
        isLoading = true
        failure = nil
        allowRemoteImages = false
        isOverflowingHTML = false
        htmlHeight = 240
        pageZoom = 1.0
        defer { isLoading = false }

        // Trigger silent optimistic mark-read immediately if list row is unread (zero modal spinner!).
        if markRead, let preview = store.rows.first(where: { $0.id == messageID }), !preview.isRead {
            Task { await store.markReadSilently(id: messageID) }
        }

        let capturedScope = store.session.currentScope
        do {
            let (response, responseScope) = try await store.session.getWithScope(
                MailDetailResponse.self,
                "/api/messages/" + mailSegment(messageID),
                expectedScope: capturedScope
            )
            guard !Task.isCancelled,
                  response.message.id == messageID,
                  store.session.isCurrentScope(responseScope) else { return }
            item = response.message
            let hasHTML = !(response.message.sanitizedHtml ?? "").isEmpty
            showPlainText = !hasHTML || preferences.defaultBodyViewMode == .plainText
            if markRead && !response.message.isRead {
                item?.isRead = true
                Task { await store.markReadSilently(id: response.message.id) }
            }
            if store.session.isCurrentScope(responseScope) {
                await store.session.contactIndex.ingest(messages: [response.message], scope: responseScope, now: store.session.clock())
            }
        } catch let apiError as APIError where apiError == .cancelled {
            return
        } catch {
            if !Task.isCancelled {
                failure = error.localizedDescription
            }
        }
    }

    private func toggleStar(_ mail: MailItem) {
        Task {
            do { item = try await store.setFlag(mail, star: !mail.isStarred) }
            catch { failure = error.localizedDescription }
        }
    }

    private func performArchive(_ mail: MailItem) {
        Task {
            do {
                try await store.archive(mail)
                onArchived?()
            } catch {
                failure = error.localizedDescription
            }
        }
    }

    private func archiveConfirmationText(_ mail: MailItem) -> String {
        let remoteEffect: String
        switch mail.remoteRemoveMode {
        case "remove_inbox_label":
            remoteEffect = "将仅移出上游收件箱（保留在 Gmail 全部邮件中）。"
        case "move_trash":
            remoteEffect = "上游收件箱邮件将移至废纸篓。"
        default:
            remoteEffect = "上游收件箱邮件将被移出。"
        }
        return "对象：《\(mail.title)》。\(remoteEffect) 信巢本地归档原件保留完好。"
    }

    private func triggerReply(_ mail: MailItem, mode: String) {
        let isForward = mode == "forward"
        Task {
            do {
                let path = mail.path + "/compose-context?mode=" + mailSegment(mode)
                let context = try await store.session.get(MailReply.self, path)
                guard context.accountId == mail.accountId else {
                    throw APIError.serverError(status: 500, code: "account_mismatch", message: "回复上下文账号不匹配。")
                }
                let seed = MailDraftSeed(
                    account: context.accountId,
                    mode: context.mode ?? mode,
                    from: context.suggestedFrom?.address ?? "",
                    fromName: context.suggestedFrom?.displayName ?? "",
                    replyTo: context.suggestedFrom?.replyTo ?? "",
                    to: isForward ? "" : (context.to ?? []).map(\.formatted).joined(separator: ", "),
                    cc: isForward ? "" : (context.cc ?? []).map(\.formatted).joined(separator: ", "),
                    subject: context.subject,
                    body: context.textBody,
                    inReplyTo: isForward ? "" : (context.inReplyTo ?? ""),
                    references: isForward ? [] : (context.references ?? []),
                    replyToMessageId: isForward ? "" : (context.replyToMessageId ?? ""),
                    forwardSourceMessageId: isForward ? (context.forwardSourceMessageId ?? mail.id) : ""
                )
                if let onComposeSeed {
                    onComposeSeed(seed)
                } else {
                    localComposeSeed = seed
                }
            } catch {
                failure = error.localizedDescription
            }
        }
    }

    private func downloadRawEML(_ mail: MailItem) {
        Task {
            do {
                let bytes = try await store.session.request(mail.path + "/raw")
                exportFileName = QuickLookTempStore.sanitizeFilename("\(mail.id).eml")
                exportRaw = RawEmailDownload(data: bytes)
                showFileExporter = true
            } catch {
                failure = error.localizedDescription
            }
        }
    }
}
