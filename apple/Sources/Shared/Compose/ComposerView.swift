import SwiftUI
import UniformTypeIdentifiers

/// Cross-platform native composer preserving 100% of LetterRoost's outbound security invariants:
/// - P0 fix: Captures `boundScope` at init, tracks & cancels all async tasks (including detached file reads)
///   on logout / session switch / disappear, and enforces `expectedScope` on EVERY request so an attachment
///   read can NEVER leak to a different server or account.
/// - P1-8 fix: Validates `expectedDraftDigest` before pairing converted plain text with fetched draft.
/// - P1-9 fix: Both draft drawer and `initialDraftID` entry points route rich HTML drafts to `RichDraftPreviewView`.
/// - P1-5 fix: Inner sheets carry `.lrSecurityOverlay()`.
@MainActor
public struct ComposerView: View {
    @Environment(\.dismiss) private var dismiss

    private let session: SessionCoordinator
    private let boundScope: SessionScope?
    private let preferredID: String
    private let initialDraftID: String
    private let preferredFrom: String
    private let preferredFromName: String
    private let preferredReplyTo: String
    private let forceConvertHTMLToPlainText: Bool
    private let convertedPlainBody: String
    private let expectedDraftDigest: String
    private let onComplete: (() -> Void)?

    @State private var fields: ComposeFields
    @State private var saved = ComposeFields()
    @State private var accounts = [ComposeAccount]()
    @State private var draft: ComposeDraft?
    @State private var drafts = [ComposeDraft]()
    @State private var showingDrafts = false
    @State private var previewingRichDraft: MailDraftSummary?
    @State private var showFullWeb = false
    @State private var showCopies = false
    @State private var importing = false
    @State private var confirmingClose = false
    @State private var confirmingSend = false
    @State private var workUpgradeNotice = false
    @State private var progress: String?
    @State private var problem: String?
    @State private var sent = false
    @State private var completed = false
    @State private var isDropTargeted = false
    @State private var activeTask: Task<Void, Never>?
    @State private var activeCancelID: UUID?

    private struct AccountList: Decodable, Sendable { let accounts: [ComposeAccount] }
    private struct DraftList: Decodable, Sendable { let drafts: [ComposeDraft] }
    private struct DraftResponse: Decodable, Sendable { let draft: ComposeDraft }
    private struct UploadResponse: Decodable, Sendable { let attachment: ComposeFile; let content_digest: String }
    private struct RemovalResponse: Decodable, Sendable { let deleted: Bool; let content_digest: String }
    private struct SendResponse: Decodable, Sendable { let sent: Bool }

    public init(session: SessionCoordinator, seed: MailDraftSeed, onComplete: (() -> Void)? = nil) {
        self.session = session
        self.boundScope = session.currentScope
        self.preferredID = seed.account
        self.initialDraftID = seed.initialDraftId.trimmingCharacters(in: .whitespacesAndNewlines)
        self.preferredFrom = seed.from.trimmingCharacters(in: .whitespacesAndNewlines)
        self.preferredFromName = seed.fromName.trimmingCharacters(in: .whitespacesAndNewlines)
        self.preferredReplyTo = seed.replyTo.trimmingCharacters(in: .whitespacesAndNewlines)
        self.forceConvertHTMLToPlainText = seed.forceConvertHTMLToPlainText
        self.convertedPlainBody = seed.body
        self.expectedDraftDigest = seed.expectedDraftDigest
        self.onComplete = onComplete

        _fields = State(initialValue: ComposeFields(
            to: seed.to,
            cc: seed.cc,
            bcc: seed.bcc,
            subject: seed.subject,
            text: seed.body,
            mode: seed.mode.isEmpty ? "compose" : seed.mode,
            inReplyTo: seed.inReplyTo,
            references: seed.references,
            replyToMessageId: seed.replyToMessageId,
            forwardSourceMessageId: seed.forwardSourceMessageId,
            forceClearHTML: seed.forceConvertHTMLToPlainText
        ))
        _showCopies = State(initialValue: !seed.cc.isEmpty || !seed.bcc.isEmpty)
    }

    private var dirty: Bool {
        if fields.forceClearHTML && draft != nil {
            return true
        }
        return draft == nil ? fields.hasContent : fields != saved
    }

    private var busy: Bool { progress != nil || completed }

    private var canSave: Bool {
        !fields.account.isEmpty && !fields.from.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    private var account: ComposeAccount? {
        accounts.first { $0.id == fields.account }
    }

    private var effectiveSensitivity: String? {
        let accSens = ComposeSecurity.rawSensitivity(account?.sensitivity)
        let draftSens: String? = (draft?.account_id == fields.account)
            ? ComposeSecurity.rawSensitivity(draft?.account_sensitivity)
            : nil
        if accSens == "work" || draftSens == "work" { return "work" }
        if accSens == "personal" && (draftSens == nil || draftSens == "personal") { return "personal" }
        if accSens == nil && draftSens == "personal" { return "personal" }
        return nil
    }

    private var isWorkAccount: Bool { effectiveSensitivity == "work" }
    private var hasKnownSensitivity: Bool { effectiveSensitivity != nil }

    private var workAccountLabel: String {
        if let name = account?.name, !name.isEmpty { return name }
        if let email = draft?.account_email, draft?.account_id == fields.account, !email.isEmpty { return email }
        return fields.from
    }

    private var sendConfirmationMessage: String {
        let prefix: String
        if workUpgradeNotice && isWorkAccount {
            prefix = "【检测到工作邮箱变更】该发件账号当前为工作邮箱，已中断原发送流程，请再次确认是否以工作邮箱外发。\n"
        } else if isWorkAccount {
            prefix = "【工作邮箱外发】请再次核对收件人与内容，避免敏感信息外泄。\n"
        } else {
            prefix = ""
        }
        let subject = fields.subject.isEmpty ? "无主题" : fields.subject
        let recipients = fields.recipients.joined(separator: "、")
        let attachmentCount = draft?.attachments.count ?? 0
        return "\(prefix)发件人　\(fields.from)\n主题　\(subject)\n收件地址　\(recipients)\n附件　\(attachmentCount) 个"
    }

    public var body: some View {
        NavigationStack {
            ZStack {
                DesignTokens.bgCanvas.ignoresSafeArea()
                VStack(spacing: 0) {
                    ScrollView {
                        VStack(alignment: .leading, spacing: DesignTokens.Spacing.md) {
                            sensitivityWarningBanner
                            envelopeCard
                            bodyAndAttachmentsCard
                        }
                        .padding(DesignTokens.Spacing.lg)
                    }
                    #if os(iOS)
                    .scrollDismissesKeyboard(.interactively)
                    #endif

                    Divider()
                    composerFooterBar
                }
            }
            .disabled(busy)
            .navigationTitle(draft == nil ? "写邮件" : "编辑草稿")
            .lrInlineNavigationTitle()
            .toolbar { composerToolbar }
            .interactiveDismissDisabled(dirty || busy)
            .task { await loadAccounts() }
            .onChange(of: session.sessionGen) { _, _ in
                cancelOngoingWork()
                if let boundScope, !session.isCurrentScope(boundScope) {
                    dismiss()
                }
            }
            .onChange(of: session.isAuthenticated) { _, authenticated in
                if !authenticated {
                    cancelOngoingWork()
                    dismiss()
                }
            }
            .onDisappear {
                cancelOngoingWork()
            }
            .sheet(isPresented: $showingDrafts) {
                draftDrawer
                    .lrSecurityOverlay()
            }
            .sheet(item: $previewingRichDraft) { summary in
                NavigationStack {
                    RichDraftPreviewView(
                        session: session,
                        draftSummary: summary,
                        onConvertToPlainText: { seed in
                            previewingRichDraft = nil
                            perform("正在载入草稿") {
                                try await loadAndConvertRichDraft(seed)
                            }
                        },
                        onOpenFullWeb: {
                            previewingRichDraft = nil
                            showFullWeb = true
                        }
                    )
                    .toolbar {
                        ToolbarItem(placement: .cancellationAction) {
                            Button("关闭") { previewingRichDraft = nil }
                        }
                    }
                }
                .lrSecurityOverlay()
            }
            .sheet(isPresented: $showFullWeb) {
                FullWebView(session: session)
                    .lrSecurityOverlay()
            }
            .fileImporter(
                isPresented: $importing,
                allowedContentTypes: [.data],
                allowsMultipleSelection: true
            ) { result in
                switch result {
                case .success(let urls):
                    if !urls.isEmpty {
                        perform("正在添加附件") { try await upload(urls) }
                    }
                case .failure:
                    problem = "无法打开所选文件，请重新选择。"
                }
            }
            .dropDestination(for: URL.self) { urls, _ in
                let fileURLs = urls.filter(\.isFileURL)
                guard !fileURLs.isEmpty, canSave, !busy else { return false }
                perform("正在添加附件") { try await upload(fileURLs) }
                return true
            } isTargeted: { targeted in
                isDropTargeted = targeted
            }
            .confirmationDialog("要保存这封邮件吗？", isPresented: $confirmingClose, titleVisibility: .visible) {
                Button("保存草稿并关闭") {
                    perform("正在保存") {
                        _ = try await save()
                        onComplete?()
                        dismiss()
                    }
                }
                .disabled(!canSave)
                Button(draft == nil ? "放弃邮件" : "放弃未保存的修改", role: .destructive) { dismiss() }
                Button("继续编辑", role: .cancel) {}
            }
            .confirmationDialog(
                isWorkAccount ? "警告：确认使用工作邮箱外发？" : "确认发送邮件？",
                isPresented: $confirmingSend,
                titleVisibility: .visible
            ) {
                if isWorkAccount {
                    Button("确认以工作邮箱发送", role: .destructive) {
                        workUpgradeNotice = false
                        perform("正在发送") { try await send(confirmedWork: true) }
                    }
                } else {
                    Button("发送") {
                        workUpgradeNotice = false
                        perform("正在发送") { try await send(confirmedWork: false) }
                    }
                }
                Button("取消", role: .cancel) { workUpgradeNotice = false }
            } message: {
                Text(sendConfirmationMessage)
            }
            .alert("未能完成操作", isPresented: Binding(get: { problem != nil }, set: { if !$0 { problem = nil } })) {
                Button("好", role: .cancel) {}
            } message: {
                Text(problem ?? "")
            }
            .alert("邮件已发送", isPresented: $sent) {
                Button("完成") {
                    onComplete?()
                    dismiss()
                }
            }
        }
        #if os(macOS)
        .frame(minWidth: 620, minHeight: 540)
        #endif
    }

    @ViewBuilder
    private var sensitivityWarningBanner: some View {
        if isWorkAccount {
            HStack(alignment: .top, spacing: DesignTokens.Spacing.sm) {
                Image(systemName: "exclamationmark.triangle.fill")
                    .foregroundStyle(DesignTokens.danger)
                    .padding(.top, 2)
                VStack(alignment: .leading, spacing: 3) {
                    Text("正在使用工作邮箱外发")
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(DesignTokens.danger)
                    Text("当前账号（\(workAccountLabel)）为工作邮箱，请仔细核对收件人与正文内容，避免敏感信息外泄。")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textPrimary)
                }
                Spacer(minLength: 0)
            }
            .padding(DesignTokens.Spacing.md)
            .background(
                DesignTokens.dangerSoft,
                in: RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous)
            )
            .overlay(
                RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous)
                    .stroke(DesignTokens.danger.opacity(0.3), lineWidth: 1)
            )
        } else if !fields.account.isEmpty && !hasKnownSensitivity {
            HStack(alignment: .top, spacing: DesignTokens.Spacing.sm) {
                Image(systemName: "exclamationmark.circle.fill")
                    .foregroundStyle(DesignTokens.warning)
                    .padding(.top, 2)
                VStack(alignment: .leading, spacing: 6) {
                    Text("发件账号敏感级别待核验")
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(DesignTokens.warning)
                    Text("当前无法确认该账号是否为工作邮箱，发送前将自动刷新并核验。")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textSecondary)
                    Button("立即刷新账号") {
                        perform("正在刷新账号") { accounts = try await fetchAccounts() }
                    }
                    .font(.caption.weight(.medium))
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                }
                Spacer(minLength: 0)
            }
            .padding(DesignTokens.Spacing.md)
            .background(
                DesignTokens.warningSoft,
                in: RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous)
            )
        }
    }

    private var envelopeCard: some View {
        VStack(alignment: .leading, spacing: DesignTokens.Spacing.sm) {
            senderPicker
            if let account, account.allowsCustomFrom {
                Divider()
                VStack(alignment: .leading, spacing: 4) {
                    HStack(spacing: DesignTokens.Spacing.sm) {
                        Text("别名")
                            .font(.subheadline)
                            .foregroundStyle(DesignTokens.textSecondary)
                            .frame(width: 48, alignment: .leading)
                        TextField("自定义发件地址", text: $fields.from)
                            .textFieldStyle(.plain)
                            .font(.subheadline)
                            .lrEmailKeyboard()
                    }
                    if !account.allowedDomains.isEmpty {
                        Text("允许域名：\(account.allowedDomains.joined(separator: ", "))")
                            .font(.caption2)
                            .foregroundStyle(DesignTokens.textTertiary)
                            .padding(.leading, 56)
                    }
                }
            }

            Divider()

            HStack(alignment: .top, spacing: 4) {
                RecipientTokenField(title: "收件人", rawLine: $fields.to, session: session)
                Button {
                    withAnimation(.snappy(duration: 0.2)) { showCopies.toggle() }
                } label: {
                    Image(systemName: showCopies ? "chevron.up.circle" : "chevron.down.circle")
                        .foregroundStyle(DesignTokens.textSecondary)
                        .padding(.top, 5)
                }
                .buttonStyle(.borderless)
                .accessibilityLabel(showCopies ? "收起抄送和密送" : "展开抄送和密送")
            }

            if showCopies {
                Divider()
                RecipientTokenField(title: "抄送", rawLine: $fields.cc, session: session)
                Divider()
                RecipientTokenField(title: "密送", rawLine: $fields.bcc, session: session)
            }

            Divider()

            HStack(spacing: DesignTokens.Spacing.sm) {
                Text("主题")
                    .font(.subheadline)
                    .foregroundStyle(DesignTokens.textSecondary)
                    .frame(width: 48, alignment: .leading)
                TextField("邮件主题", text: $fields.subject)
                    .textFieldStyle(.plain)
                    .font(.subheadline.weight(.medium))
            }
        }
        .padding(DesignTokens.Spacing.md)
        .lrCardChrome()
    }

    @ViewBuilder
    private var senderPicker: some View {
        if accounts.isEmpty {
            Button("重新加载发件账号") { Task { await loadAccounts() } }
                .font(.subheadline)
                .foregroundStyle(DesignTokens.brand)
        } else {
            Menu {
                ForEach(accounts) { item in
                    Section(item.menuSectionTitle) {
                        ForEach(item.senders) { identity in
                            Button { select(item, identity) } label: {
                                if item.id == fields.account && identity.email.lowercased() == fields.from.lowercased() {
                                    Label(identity.email, systemImage: "checkmark")
                                } else {
                                    Text(identity.email)
                                }
                            }
                        }
                    }
                }
            } label: {
                HStack(spacing: DesignTokens.Spacing.sm) {
                    Text("发件人")
                        .font(.subheadline)
                        .foregroundStyle(DesignTokens.textSecondary)
                        .frame(width: 48, alignment: .leading)
                    VStack(alignment: .leading, spacing: 2) {
                        Text(fields.from.isEmpty ? "选择发件账号" : fields.from)
                            .font(.subheadline)
                            .foregroundStyle(DesignTokens.textPrimary)
                            .lineLimit(1)
                        if let account {
                            HStack(spacing: 5) {
                                AccountColorDot(accountID: account.id, size: 6)
                                if !account.name.isEmpty {
                                    Text(account.name)
                                        .font(.caption)
                                        .foregroundStyle(DesignTokens.textSecondary)
                                }
                                if account.isWork {
                                    Text("工作邮箱")
                                        .font(.caption2.weight(.semibold))
                                        .foregroundStyle(DesignTokens.danger)
                                        .padding(.horizontal, 5)
                                        .padding(.vertical, 1)
                                        .background(DesignTokens.dangerSoft, in: Capsule())
                                }
                            }
                        }
                    }
                    Spacer()
                    Image(systemName: "chevron.up.chevron.down")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textTertiary)
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
        }
    }

    private var bodyAndAttachmentsCard: some View {
        VStack(alignment: .leading, spacing: DesignTokens.Spacing.md) {
            ZStack(alignment: .topLeading) {
                if fields.text.isEmpty {
                    Text("撰写正文…")
                        .font(.body)
                        .foregroundStyle(DesignTokens.textTertiary)
                        .padding(.top, 8)
                        .padding(.leading, 4)
                        .allowsHitTesting(false)
                }
                TextEditor(text: $fields.text)
                    .font(.body)
                    .foregroundStyle(DesignTokens.textPrimary)
                    .scrollContentBackground(.hidden)
                    .frame(minHeight: 220)
            }

            if let files = draft?.attachments, !files.isEmpty {
                Divider()
                VStack(alignment: .leading, spacing: DesignTokens.Spacing.sm) {
                    Text("附件 · \(files.count)")
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(DesignTokens.textSecondary)
                        .monospacedDigit()
                    ForEach(files) { file in
                        HStack(spacing: DesignTokens.Spacing.sm) {
                            Image(systemName: "doc.fill")
                                .foregroundStyle(DesignTokens.brand)
                            VStack(alignment: .leading, spacing: 1) {
                                Text(file.filename)
                                    .font(.footnote.weight(.medium))
                                    .foregroundStyle(DesignTokens.textPrimary)
                                    .lineLimit(1)
                                    .truncationMode(.middle)
                                Text(ByteCountFormatter.string(fromByteCount: file.size, countStyle: .file))
                                    .font(.caption2)
                                    .foregroundStyle(DesignTokens.textSecondary)
                                    .monospacedDigit()
                            }
                            Spacer()
                            Button(role: .destructive) {
                                perform("正在移除附件") { try await remove(file) }
                            } label: {
                                Image(systemName: "minus.circle.fill")
                                    .foregroundStyle(DesignTokens.danger)
                            }
                            .buttonStyle(.plain)
                            .accessibilityLabel("移除附件 \(file.filename)")
                        }
                        .padding(.horizontal, 10)
                        .padding(.vertical, 8)
                        .background(
                            DesignTokens.bgSubtle,
                            in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                        )
                    }
                }
            }

            Divider()

            HStack {
                Button { importing = true } label: {
                    Label("添加附件", systemImage: "paperclip")
                        .font(.footnote.weight(.medium))
                }
                .buttonStyle(.bordered)
                .controlSize(.small)
                .disabled(!canSave)

                Spacer()
                Text("每个文件最大 25 MB；添加附件时自动保存草稿")
                    .font(.caption2)
                    .foregroundStyle(DesignTokens.textTertiary)
            }
        }
        .padding(DesignTokens.Spacing.md)
        .lrCardChrome()
        .overlay(
            RoundedRectangle(cornerRadius: DesignTokens.Radius.card, style: .continuous)
                .stroke(isDropTargeted ? DesignTokens.brand : Color.clear, lineWidth: 2)
        )
    }

    private var composerFooterBar: some View {
        HStack(spacing: DesignTokens.Spacing.md) {
            Button {
                perform("正在读取草稿") {
                    let scope = try requireActiveScope()
                    let data = try await session.request("/api/drafts", expectedScope: scope)
                    drafts = try JSONDecoder().decode(DraftList.self, from: data).drafts
                    showingDrafts = true
                }
            } label: {
                Label("草稿箱", systemImage: "tray.full")
                    .font(.footnote.weight(.medium))
            }
            .buttonStyle(.bordered)
            .controlSize(.small)
            .disabled(busy || dirty || accounts.isEmpty)

            Spacer()

            if let progress {
                HStack(spacing: 6) {
                    ProgressView().controlSize(.small)
                    Text(progress)
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textSecondary)
                }
            } else if draft != nil && !dirty {
                Label("已保存", systemImage: "checkmark")
                    .font(.caption)
                    .foregroundStyle(DesignTokens.success)
            }

            Spacer()

            Button("保存草稿") {
                perform("正在保存") { _ = try await save() }
            }
            .font(.footnote.weight(.medium))
            .buttonStyle(.bordered)
            .controlSize(.small)
            .disabled(!canSave || busy || !dirty)
        }
        .padding(.horizontal, DesignTokens.Spacing.lg)
        .padding(.vertical, DesignTokens.Spacing.sm)
        .background(DesignTokens.bgElevated)
    }

    @ToolbarContentBuilder
    private var composerToolbar: some ToolbarContent {
        ToolbarItem(placement: .cancellationAction) {
            Button("关闭") {
                if dirty { confirmingClose = true } else { dismiss() }
            }
            .disabled(busy)
        }
        ToolbarItem(placement: .confirmationAction) {
            Button {
                validateAndPrepareSend()
            } label: {
                HStack(spacing: 4) {
                    Image(systemName: "paperplane.fill")
                    Text(isWorkAccount ? "工作外发" : "发送")
                }
                .font(.subheadline.weight(.semibold))
                .foregroundStyle(DesignTokens.textOnFill)
                .padding(.horizontal, 12)
                .padding(.vertical, 6)
                .background(
                    isWorkAccount ? DesignTokens.dangerFill : DesignTokens.brandFill,
                    in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                )
            }
            .buttonStyle(.plain)
            .disabled(!canSave || busy)
            .keyboardShortcut(.return, modifiers: .command)
            .accessibilityLabel(isWorkAccount ? "以工作邮箱发送" : "发送")
        }
    }

    private var draftDrawer: some View {
        NavigationStack {
            List(drafts) { item in
                Button {
                    if !item.html_body.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                        // P1-9: Route rich HTML draft uniformly to RichDraftPreviewView instead of error alert.
                        showingDrafts = false
                        previewingRichDraft = makeSummary(from: item)
                    } else {
                        open(item)
                    }
                } label: {
                    VStack(alignment: .leading, spacing: 4) {
                        HStack {
                            Text(item.subject.isEmpty ? "（无主题）" : item.subject)
                                .font(.subheadline.weight(.semibold))
                                .foregroundStyle(DesignTokens.textPrimary)
                                .lineLimit(1)
                            Spacer()
                            if !item.html_body.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                                Text("HTML 预览")
                                    .font(.caption2.weight(.semibold))
                                    .foregroundStyle(DesignTokens.Domain.ai)
                                    .padding(.horizontal, 6)
                                    .padding(.vertical, 2)
                                    .background(DesignTokens.Domain.aiSoft, in: Capsule())
                            }
                        }
                        Text(item.account_email)
                            .font(.caption)
                            .foregroundStyle(DesignTokens.textSecondary)
                        if item.html_body.isEmpty {
                            Text(item.text_body)
                                .font(.footnote)
                                .foregroundStyle(DesignTokens.textSecondary)
                                .lineLimit(2)
                        } else {
                            Text("包含 HTML 富文本排版 · 点击预览并选择编辑方式")
                                .font(.caption)
                                .foregroundStyle(DesignTokens.Domain.ai)
                        }
                    }
                    .padding(.vertical, 2)
                }
                .buttonStyle(.plain)
            }
            .overlay {
                if drafts.isEmpty {
                    ContentUnavailableView("暂无草稿", systemImage: "tray")
                }
            }
            .navigationTitle("草稿箱")
            .lrInlineNavigationTitle()
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("关闭") { showingDrafts = false }
                }
            }
        }
        #if os(macOS)
        .frame(minWidth: 420, minHeight: 380)
        #endif
    }

    // MARK: - Scope Enforcement & Task Cancellation (P0)

    private func requireActiveScope() throws -> SessionScope {
        guard let boundScope, session.isCurrentScope(boundScope) else {
            throw APIError.cancelled
        }
        return boundScope
    }

    private func cancelOngoingWork() {
        activeTask?.cancel()
        activeTask = nil
        if let id = activeCancelID {
            session.unregisterCancellableTask(id)
            activeCancelID = nil
        }
    }

    private func makeSummary(from draft: ComposeDraft) -> MailDraftSummary {
        let matchedAcc = accounts.first(where: { $0.id == draft.account_id })
        return MailDraftSummary(
            id: draft.id,
            accountId: draft.account_id,
            accountName: matchedAcc?.name ?? "",
            accountEmail: draft.account_email.isEmpty ? (matchedAcc?.email ?? "") : draft.account_email,
            accountSensitivity: draft.account_sensitivity ?? matchedAcc?.sensitivity,
            subject: draft.subject,
            textBody: draft.text_body,
            htmlBody: draft.html_body,
            updatedAt: "",
            createdBy: nil,
            to: draft.to.map { MailAddress(address: $0.address, name: $0.name) },
            cc: draft.cc.map { MailAddress(address: $0.address, name: $0.name) },
            bcc: draft.bcc.map { MailAddress(address: $0.address, name: $0.name) },
            attachments: draft.attachments.map { MailDraftSummary.Attachment(id: $0.id, filename: $0.filename, size: $0.size) }
        )
    }

    // MARK: - Actions & Security Verification

    private func validateAndPrepareSend() {
        let recipients = fields.recipients
        guard !recipients.isEmpty else {
            problem = "请至少填写一个收件地址。"
            return
        }
        let parsed = recipients.map { RecipientParser.parseOne($0) }
        guard parsed.allSatisfy(\.isValid) else {
            problem = "请检查收件地址格式，多个邮箱请用逗号分隔或生成芯片。"
            return
        }
        perform("正在核验发件账号") { try await prepareSendConfirmation() }
    }

    private func perform(_ title: String, action: @escaping @MainActor () async throws -> Void) {
        guard !busy else { return }
        progress = title
        let task = Task { @MainActor in
            defer {
                progress = nil
                activeTask = nil
            }
            do {
                try await action()
            } catch let apiError as APIError where apiError == .cancelled {
                return
            } catch is CancellationError {
                return
            } catch let apiError as APIError where apiError.isConflict {
                problem = "草稿或附件已在其他位置变更。请先复制未保存的文字，再从草稿箱重新打开核对。"
            } catch {
                problem = error.localizedDescription
            }
        }
        activeTask = task
        let regID = session.registerCancellableTask { task.cancel() }
        if let prev = activeCancelID {
            session.unregisterCancellableTask(prev)
        }
        activeCancelID = regID
    }

    private func fetchAccounts() async throws -> [ComposeAccount] {
        let scope = try requireActiveScope()
        let data = try await session.request("/api/accounts", expectedScope: scope)
        return try JSONDecoder().decode(AccountList.self, from: data).accounts
    }

    private func loadAccounts() async {
        guard !busy, accounts.isEmpty else { return }
        progress = "正在读取账号"
        defer { progress = nil }
        do {
            let scope = try requireActiveScope()
            accounts = try await fetchAccounts()
            guard !accounts.isEmpty else {
                throw ComposeProblem("暂无发件账号，请先在完整网页版中添加邮箱。")
            }
            if !initialDraftID.isEmpty && draft == nil {
                let data = try await session.request("/api/drafts/\(try safeID(initialDraftID))", expectedScope: scope)
                let loaded = try JSONDecoder().decode(DraftResponse.self, from: data).draft
                if !loaded.html_body.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                    if forceConvertHTMLToPlainText {
                        // P1-8: Ensure remote draft digest did not drift between preview and composer open.
                        try ComposeSecurity.validateRichDraftConversion(
                            expectedDigest: expectedDraftDigest,
                            fetchedDraft: loaded
                        )
                        open(loaded, overridePlainBody: convertedPlainBody)
                    } else {
                        // P1-9: Route rich HTML draft uniformly to RichDraftPreviewView!
                        previewingRichDraft = makeSummary(from: loaded)
                    }
                    return
                }
                open(loaded)
                return
            }

            let selected = accounts.first { $0.id == preferredID }
                ?? (preferredID.isEmpty ? accounts.first { $0.has_credentials && $0.sync_status != "disabled" } ?? accounts.first : nil)
            if let selected {
                if !preferredFrom.isEmpty,
                   let matched = selected.senders.first(where: { $0.email.lowercased() == preferredFrom.lowercased() }) {
                    select(selected, matched)
                    if fields.name.isEmpty && !preferredFromName.isEmpty { fields.name = preferredFromName }
                    if fields.replyTo.isEmpty && !preferredReplyTo.isEmpty { fields.replyTo = preferredReplyTo }
                } else if !preferredFrom.isEmpty && selected.allowsSenderAddress(preferredFrom) {
                    fields.account = selected.id
                    fields.from = preferredFrom
                    fields.name = preferredFromName
                    fields.replyTo = preferredReplyTo
                } else if let identity = selected.senders.first(where: { $0.is_default }) ?? selected.senders.first {
                    select(selected, identity)
                }
            }
        } catch let apiError as APIError where apiError == .cancelled {
            return
        } catch is CancellationError {
            return
        } catch {
            problem = error.localizedDescription
        }
    }

    private func loadAndConvertRichDraft(_ seed: MailDraftSeed) async throws {
        let scope = try requireActiveScope()
        let data = try await session.request("/api/drafts/\(try safeID(seed.initialDraftId))", expectedScope: scope)
        let loaded = try JSONDecoder().decode(DraftResponse.self, from: data).draft
        try ComposeSecurity.validateRichDraftConversion(
            expectedDigest: seed.expectedDraftDigest,
            fetchedDraft: loaded
        )
        open(loaded, overridePlainBody: seed.body)
    }

    private func select(_ item: ComposeAccount, _ identity: ComposeAccount.Identity) {
        fields.account = item.id
        fields.from = identity.email
        fields.name = identity.display_name
        fields.replyTo = identity.reply_to
    }

    private func open(_ item: ComposeDraft, overridePlainBody: String? = nil) {
        draft = item
        fields = ComposeFields(
            account: item.account_id,
            from: item.from_address,
            name: item.from_name,
            replyTo: item.reply_to,
            to: item.to.map(\.formatted).joined(separator: ", "),
            cc: item.cc.map(\.formatted).joined(separator: ", "),
            bcc: item.bcc.map(\.formatted).joined(separator: ", "),
            subject: item.subject,
            text: overridePlainBody ?? item.text_body,
            mode: item.mode,
            inReplyTo: item.in_reply_to,
            references: item.references,
            replyToMessageId: item.reply_to_message_id,
            forwardSourceMessageId: item.forward_source_message_id,
            forceClearHTML: overridePlainBody != nil
        )
        saved = fields
        if overridePlainBody != nil {
            saved.forceClearHTML = false
        }
        showCopies = !item.cc.isEmpty || !item.bcc.isEmpty
        showingDrafts = false
        if accounts.first(where: { $0.id == item.account_id }) == nil {
            let capturedScope = boundScope
            Task { @MainActor in
                guard let capturedScope, session.isCurrentScope(capturedScope) else { return }
                if let refreshed = try? await fetchAccounts(), session.isCurrentScope(capturedScope) {
                    accounts = refreshed
                }
            }
        }
    }

    private func safeID(_ id: String) throws -> String {
        guard !id.isEmpty, let encoded = id.addingPercentEncoding(withAllowedCharacters: .alphanumerics) else {
            throw ComposeProblem("草稿或附件编号无效。")
        }
        return encoded
    }

    private func save() async throws -> ComposeDraft {
        let scope = try requireActiveScope()
        guard canSave else { throw ComposeProblem("请选择发件账号。") }
        var endpoint = "/api/drafts"
        if let existing = draft {
            if !dirty { return existing }
            endpoint += "/" + (try safeID(existing.id))
        }
        let body = try fields.payload(original: draft)
        let data = try await session.request(
            endpoint,
            method: draft == nil ? "POST" : "PUT",
            body: body,
            draftDigest: draft?.content_digest,
            expectedScope: scope
        )
        let result = try JSONDecoder().decode(DraftResponse.self, from: data).draft
        let reviewedFiles = Set((draft?.attachments ?? []).map(\.id))
        draft = result
        fields.forceClearHTML = false
        saved = fields
        guard Set(result.attachments.map(\.id)) == reviewedFiles else {
            throw ComposeProblem("附件列表发生变化，请核对后再发送。")
        }
        return result
    }

    private func prepareSendConfirmation() async throws {
        let latestAccounts = try await fetchAccounts()
        accounts = latestAccounts
        guard let latestAccount = latestAccounts.first(where: { $0.id == fields.account }) else {
            throw ComposeProblem("无法找到当前发件账号，已阻止发送。请刷新账号列表后重试。")
        }
        guard latestAccount.allowsSenderAddress(fields.from) else {
            throw ComposeProblem("发件地址不在当前账号允许的发件身份或别名域名范围内。")
        }
        guard ComposeSecurity.resolveLiveSensitivity(
            accountID: fields.account,
            accounts: latestAccounts,
            draft: draft
        ) != nil else {
            throw ComposeProblem("无法确认当前发件账号的敏感级别（个人/工作邮箱），已阻止发送。请刷新账号列表后重试。")
        }
        workUpgradeNotice = false
        confirmingSend = true
    }

    private func send(confirmedWork: Bool) async throws {
        let scope = try requireActiveScope()
        let latestAccounts = try await fetchAccounts()
        accounts = latestAccounts
        guard let latestAccount = latestAccounts.first(where: { $0.id == fields.account }) else {
            throw ComposeProblem("无法找到当前发件账号，已阻止发送。请刷新账号列表后重试。")
        }
        guard latestAccount.allowsSenderAddress(fields.from) else {
            throw ComposeProblem("发件地址不在当前账号允许的发件身份或别名域名范围内。")
        }
        guard let preSaveSensitivity = ComposeSecurity.resolveLiveSensitivity(
            accountID: fields.account,
            accounts: latestAccounts,
            draft: draft
        ) else {
            throw ComposeProblem("无法确认当前发件账号的敏感级别（个人/工作邮箱），已阻止发送。请刷新账号列表后重试。")
        }
        if preSaveSensitivity == "work" && !confirmedWork {
            workUpgradeNotice = true
            confirmingSend = true
            return
        }

        let current = try await save()
        guard let postSaveSensitivity = ComposeSecurity.resolveLiveSensitivity(
            accountID: fields.account,
            accounts: latestAccounts,
            draft: current
        ) else {
            throw ComposeProblem("无法确认草稿发件账号的敏感级别，已阻止发送。请刷新后重试。")
        }
        if postSaveSensitivity == "work" && !confirmedWork {
            workUpgradeNotice = true
            confirmingSend = true
            return
        }

        let endpoint = "/api/drafts/\(try safeID(current.id))/send"
        let body = try JSONEncoder().encode([
            "idempotency_key": ComposeSecurity.idempotencyKey(forDraftID: current.id),
            "expected_content_digest": current.content_digest
        ])
        do {
            let result = try await session.request(endpoint, method: "POST", body: body, expectedScope: scope)
            guard try JSONDecoder().decode(SendResponse.self, from: result).sent else {
                throw ComposeProblem("服务器未确认发送。")
            }
            if session.isCurrentScope(scope) {
                let sentAddresses = fields.recipients.map { RecipientParser.parseOne($0) }
                    .filter(\.isValid)
                    .map { MailAddress(address: $0.address, name: $0.displayName) }
                await session.contactIndex.ingest(addresses: sentAddresses, scope: scope, now: session.clock())
            }
            completed = true
            sent = true
        } catch let apiError as APIError where apiError == .cancelled {
            throw apiError
        } catch let apiError as APIError where apiError.isConflict {
            throw ComposeProblem("未确认发送成功，请先检查已发送邮件，避免重复发送。请复制未保存的文字，再从草稿箱重新打开核对。")
        } catch {
            throw ComposeProblem("未确认发送成功，请先检查已发送邮件，避免重复发送。\n\(error.localizedDescription)")
        }
    }

    private func upload(_ urls: [URL]) async throws {
        // P0 fix: Capture bound scope before save & off-main file read; cancel detached read on logout/switch;
        // re-verify scope before constructing/sending the multipart POST request.
        let scope = try requireActiveScope()
        let current = try await save()
        let endpoint = "/api/drafts/\(try safeID(current.id))/attachments"

        for (index, url) in urls.enumerated() {
            try Task.checkCancellation()
            guard session.isCurrentScope(scope) else { throw APIError.cancelled }

            progress = "正在添加 \(index + 1)/\(urls.count)"
            let boundary = UUID().uuidString
            let readTask = Task.detached(priority: .userInitiated) { () throws -> Data in
                try Task.checkCancellation()
                return try ComposeSecurity.encodeMultipartFile(url: url, boundary: boundary)
            }
            let readCancelID = session.registerCancellableTask { readTask.cancel() }
            let body: Data
            do {
                body = try await readTask.value
                session.unregisterCancellableTask(readCancelID)
            } catch {
                session.unregisterCancellableTask(readCancelID)
                throw error
            }

            try Task.checkCancellation()
            guard session.isCurrentScope(scope) else { throw APIError.cancelled }

            let data = try await session.request(
                endpoint,
                method: "POST",
                body: body,
                contentType: "multipart/form-data; boundary=\(boundary)",
                draftDigest: draft?.content_digest,
                expectedScope: scope
            )
            guard session.isCurrentScope(scope) else { throw APIError.cancelled }

            let response = try JSONDecoder().decode(UploadResponse.self, from: data)
            draft?.attachments.append(response.attachment)
            draft?.content_digest = response.content_digest
        }
    }

    private func remove(_ file: ComposeFile) async throws {
        let scope = try requireActiveScope()
        guard let existing = draft else { return }
        let endpoint = "/api/drafts/\(try safeID(existing.id))/attachments/\(try safeID(file.id))"
        let data = try await session.request(
            endpoint,
            method: "DELETE",
            draftDigest: existing.content_digest,
            expectedScope: scope
        )
        let response = try JSONDecoder().decode(RemovalResponse.self, from: data)
        guard response.deleted else { throw ComposeProblem("未能移除附件。") }
        draft?.attachments.removeAll { $0.id == file.id }
        draft?.content_digest = response.content_digest
    }
}
