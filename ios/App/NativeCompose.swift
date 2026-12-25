import Foundation
import SwiftUI
import UniformTypeIdentifiers

private struct ComposeAccount: Decodable, Identifiable {
    struct Identity: Decodable, Identifiable {
        let id, email, display_name, reply_to: String
        let is_default: Bool
    }
    let id, name, email, sync_status: String
    let sensitivity: String?
    let allow_custom_from: Bool?
    let allowed_from_domains: [String]?
    let identities: [Identity]?
    let has_credentials: Bool

    var isWork: Bool { sensitivity == "work" }
    var allowsCustomFrom: Bool { allow_custom_from == true }
    var allowedDomains: [String] { allowed_from_domains ?? [] }
    var menuSectionTitle: String { (name.isEmpty ? email : name) + (isWork ? "（工作邮箱）" : "") }

    var senders: [Identity] {
        var result = identities ?? []
        if !email.isEmpty && !result.contains(where: { $0.email.lowercased() == email.lowercased() }) {
            result.insert(Identity(id: "primary", email: email, display_name: "", reply_to: "", is_default: false), at: 0)
        }
        return result
    }

    func allowsSenderAddress(_ address: String) -> Bool {
        let clean = address.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !clean.isEmpty else { return false }
        if senders.contains(where: { $0.email.lowercased() == clean }) { return true }
        guard allowsCustomFrom else { return false }
        let parts = clean.split(separator: "@", omittingEmptySubsequences: false)
        guard parts.count == 2, !parts[0].isEmpty, !parts[1].isEmpty else { return false }
        let domain = String(parts[1])
        let allowed = allowedDomains.map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }.filter { !$0.isEmpty }
        if allowed.isEmpty { return false }
        return allowed.contains(domain)
    }
}

private struct ComposeFile: Decodable, Identifiable {
    let id, filename: String
    let size: Int64
}

private struct ComposeDraft: Decodable, Identifiable {
    struct Address: Decodable, Equatable {
        let address: String
        let name: String?

        var formatted: String {
            guard let name, !name.isEmpty else { return address }
            let quoted = name.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")
            return "\"\(quoted)\" <\(address)>"
        }
    }

    let id, account_id, account_email, from_address, from_name, reply_to: String
    let account_sensitivity: String?
    let subject, text_body, html_body, mode, in_reply_to, reply_to_message_id, forward_source_message_id: String
    let references: [String]
    let to, cc, bcc: [Address]
    var attachments: [ComposeFile]
    var content_digest: String
}

private struct ComposeFields: Equatable {
    var account = ""
    var from = ""
    var name = ""
    var replyTo = ""
    var to = ""
    var cc = ""
    var bcc = ""
    var subject = ""
    var text = ""
    var mode = "compose"
    var inReplyTo = ""
    var references = [String]()
    var replyToMessageId = ""
    var forwardSourceMessageId = ""

    var hasContent: Bool {
        [to, cc, bcc, subject, text].contains { !$0.isEmpty }
    }

    // Keep commas inside quoted display names, e.g. "Chen, Li" <li@example.org>.
    static func split(_ line: String) -> [String] {
        var items = [String]()
        var part = ""
        var quoted = false
        var escaped = false
        for char in line {
            if !quoted && (",;，；".contains(char) || char.isNewline) {
                items.append(part)
                part = ""
                continue
            }
            if !escaped && char == "\"" { quoted.toggle() }
            escaped = quoted && !escaped && char == "\\"
            part.append(char)
        }
        items.append(part)
        return items.map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }.filter { !$0.isEmpty }
    }

    var recipients: [String] { Self.split(to) + Self.split(cc) + Self.split(bcc) }

    func payload(original: ComposeDraft?) throws -> Data {
        // Retain structured names and addresses when editing only the body of a saved draft.
        func addresses(_ line: String, _ previous: [ComposeDraft.Address]?) -> Any {
            if let previous, line == previous.map(\.formatted).joined(separator: ", ") {
                return previous.map { ["name": $0.name ?? "", "address": $0.address] }
            }
            return Self.split(line)
        }
        let effectiveMode = original?.mode ?? (mode.isEmpty ? "compose" : mode)
        let effectiveInReplyTo = original?.in_reply_to ?? inReplyTo
        let effectiveReferences = original?.references ?? references
        let effectiveReplyToMessageID = original?.reply_to_message_id ?? replyToMessageId
        let effectiveForwardSourceID = original?.forward_source_message_id ?? forwardSourceMessageId
        let fields: [String: Any] = [
            "account_id": account, "from_address": from, "from_name": name, "reply_to": replyTo,
            "to": addresses(to, original?.to), "cc": addresses(cc, original?.cc),
            "bcc": addresses(bcc, original?.bcc),
            "subject": subject, "text_body": text, "mode": effectiveMode,
            "in_reply_to": effectiveInReplyTo, "references": effectiveReferences,
            "reply_to_message_id": effectiveReplyToMessageID,
            "forward_source_message_id": effectiveForwardSourceID
        ]
        return try JSONSerialization.data(withJSONObject: fields)
    }
}

private struct ComposeProblem: LocalizedError {
    let errorDescription: String?
    init(_ text: String) { errorDescription = text }
}

@MainActor
struct NativeCompose: View {
    @Environment(\.dismiss) private var dismiss
    private let session: WebSession
    private let preferredID: String
    private let initialDraftID: String
    private let preferredFrom: String
    private let preferredFromName: String
    private let preferredReplyTo: String
    @State private var fields: ComposeFields
    @State private var saved = ComposeFields()
    @State private var accounts = [ComposeAccount]()
    @State private var draft: ComposeDraft?
    @State private var drafts = [ComposeDraft]()
    @State private var showingDrafts = false
    @State private var showCopies = false
    @State private var importing = false
    @State private var confirmingClose = false
    @State private var confirmingSend = false
    @State private var workUpgradeNotice = false
    @State private var progress: String?
    @State private var problem: String?
    @State private var sent = false
    @State private var completed = false

    init(session: WebSession, seed: MailDraftSeed) {
        self.session = session
        preferredID = seed.account
        initialDraftID = seed.initialDraftId.trimmingCharacters(in: .whitespacesAndNewlines)
        preferredFrom = seed.from.trimmingCharacters(in: .whitespacesAndNewlines)
        preferredFromName = seed.fromName.trimmingCharacters(in: .whitespacesAndNewlines)
        preferredReplyTo = seed.replyTo.trimmingCharacters(in: .whitespacesAndNewlines)
        _fields = State(initialValue: ComposeFields(
            to: seed.to,
            cc: seed.cc,
            subject: seed.subject,
            text: seed.body,
            mode: seed.mode.isEmpty ? "compose" : seed.mode,
            inReplyTo: seed.inReplyTo,
            references: seed.references,
            replyToMessageId: seed.replyToMessageId,
            forwardSourceMessageId: seed.forwardSourceMessageId
        ))
        _showCopies = State(initialValue: !seed.cc.isEmpty)
    }

    private var dirty: Bool { draft == nil ? fields.hasContent : fields != saved }
    private var busy: Bool { progress != nil || completed }
    private var canSave: Bool { !fields.account.isEmpty && !fields.from.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
    private var account: ComposeAccount? { accounts.first { $0.id == fields.account } }

    private static func rawSensitivity(_ raw: String?) -> String? {
        guard let value = raw?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
              !value.isEmpty else { return nil }
        return value
    }

    private static func resolveLiveSensitivity(
        accountID: String,
        accounts: [ComposeAccount],
        draft: ComposeDraft?
    ) -> String? {
        let matchedAccount = accounts.first { $0.id == accountID }
        let accSens = rawSensitivity(matchedAccount?.sensitivity)
        let draftSens: String? = (draft?.account_id == accountID)
            ? rawSensitivity(draft?.account_sensitivity)
            : nil
        if accSens == "work" || draftSens == "work" { return "work" }
        guard matchedAccount != nil, accSens == "personal" else { return nil }
        if let draftSens, draftSens != "personal" { return nil }
        return "personal"
    }

    private var effectiveSensitivity: String? {
        let accSens = Self.rawSensitivity(account?.sensitivity)
        let draftSens: String? = (draft?.account_id == fields.account)
            ? Self.rawSensitivity(draft?.account_sensitivity)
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

    var body: some View {
        NavigationStack {
            Form {
                if isWorkAccount {
                    Section {
                        HStack(alignment: .top, spacing: 10) {
                            Image(systemName: "exclamationmark.triangle.fill")
                                .foregroundStyle(.red)
                                .padding(.top, 2)
                            VStack(alignment: .leading, spacing: 3) {
                                Text("正在使用工作邮箱外发")
                                    .font(.subheadline.weight(.semibold))
                                    .foregroundStyle(.red)
                                Text("当前账号（\(workAccountLabel)）为工作邮箱，请仔细核对收件人与正文内容，避免敏感信息外泄。")
                                    .font(.caption)
                                    .foregroundStyle(.primary)
                            }
                        }
                        .padding(.vertical, 4)
                        .listRowBackground(Color.red.opacity(0.1))
                    }
                } else if !fields.account.isEmpty && !hasKnownSensitivity {
                    Section {
                        HStack(alignment: .top, spacing: 10) {
                            Image(systemName: "exclamationmark.circle.fill")
                                .foregroundStyle(.orange)
                                .padding(.top, 2)
                            VStack(alignment: .leading, spacing: 4) {
                                Text("发件账号敏感级别待核验")
                                    .font(.subheadline.weight(.semibold))
                                    .foregroundStyle(.orange)
                                Text("当前无法确认该账号是否为工作邮箱，发送前将自动刷新并核验。")
                                    .font(.caption)
                                    .foregroundStyle(.secondary)
                                Button("立即刷新账号") {
                                    perform("正在刷新账号") {
                                        accounts = try await fetchAccounts()
                                    }
                                }
                                .font(.caption.weight(.medium))
                                .buttonStyle(.bordered)
                                .controlSize(.small)
                            }
                        }
                        .padding(.vertical, 4)
                    }
                }
                Section {
                    sender
                    if let account, account.allowsCustomFrom {
                        VStack(alignment: .leading, spacing: 4) {
                            HStack {
                                Text("别名").foregroundStyle(.secondary)
                                TextField("自定义发件地址", text: $fields.from)
                                    .keyboardType(.emailAddress)
                                    .textInputAutocapitalization(.never)
                                    .autocorrectionDisabled()
                            }
                            if !account.allowedDomains.isEmpty {
                                Text("允许域名：\(account.allowedDomains.joined(separator: ", "))")
                                    .font(.caption2)
                                    .foregroundStyle(.secondary)
                            }
                        }
                    }
                    HStack(alignment: .firstTextBaseline) {
                        recipient("收件人", $fields.to)
                        Button {
                            withAnimation { showCopies.toggle() }
                        } label: {
                            Image(systemName: showCopies ? "chevron.up.circle" : "chevron.down.circle")
                        }
                        .buttonStyle(.borderless)
                        .accessibilityLabel(showCopies ? "收起抄送和密送" : "展开抄送和密送")
                    }
                    if showCopies {
                        recipient("抄送", $fields.cc)
                        recipient("密送", $fields.bcc)
                    }
                    HStack {
                        Text("主题").foregroundStyle(.secondary)
                        TextField("邮件主题", text: $fields.subject)
                    }
                }
                Section {
                    TextField("撰写正文…", text: $fields.text, axis: .vertical)
                        .lineLimit(9...)
                        .frame(minHeight: 200, alignment: .topLeading)
                    ForEach(draft?.attachments ?? []) { file in
                        HStack {
                            Image(systemName: "doc.fill").foregroundStyle(.tint)
                            VStack(alignment: .leading) {
                                Text(file.filename).lineLimit(1).truncationMode(.middle)
                                Text(ByteCountFormatter.string(fromByteCount: file.size, countStyle: .file))
                                    .font(.caption).foregroundStyle(.secondary)
                            }
                            Spacer()
                            Button(role: .destructive) {
                                perform("正在移除附件") { try await remove(file) }
                            } label: {
                                Image(systemName: "minus.circle")
                            }
                            .buttonStyle(.borderless)
                            .accessibilityLabel("移除附件 \(file.filename)")
                        }
                    }
                    Button { importing = true } label: {
                        Label("添加附件", systemImage: "paperclip")
                    }.disabled(!canSave)
                } footer: {
                    Text("添加附件时会将邮件保存到草稿箱。每个文件最多 25 MB。")
                }
            }
            .scrollDismissesKeyboard(.interactively)
            .disabled(busy)
            .navigationTitle(draft == nil ? "写邮件" : "编辑草稿")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar { controls }
            .interactiveDismissDisabled(dirty || busy)
            .task { await loadAccounts() }
            .sheet(isPresented: $showingDrafts) { draftList }
            .fileImporter(isPresented: $importing, allowedContentTypes: [.data], allowsMultipleSelection: true) { result in
                switch result {
                case .success(let urls):
                    if !urls.isEmpty {
                        perform("正在添加附件") { try await upload(urls) }
                    }
                case .failure:
                    problem = "无法打开所选文件，请重新选择。"
                }
            }
            .confirmationDialog("要保存这封邮件吗？", isPresented: $confirmingClose, titleVisibility: .visible) {
                Button("保存草稿并关闭") {
                    perform("正在保存") { _ = try await save(); dismiss() }
                }.disabled(!canSave)
                Button(draft == nil ? "放弃邮件" : "放弃未保存的修改", role: .destructive) { dismiss() }
                Button("继续编辑", role: .cancel) {}
            }
            .confirmationDialog(isWorkAccount ? "警告：确认使用工作邮箱外发？" : "确认发送邮件？",
                                isPresented: $confirmingSend, titleVisibility: .visible) {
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
            } message: { Text(problem ?? "") }
            .alert("邮件已发送", isPresented: $sent) {
                Button("完成") { dismiss() }
            }
        }
    }

    @ToolbarContentBuilder private var controls: some ToolbarContent {
        ToolbarItem(placement: .cancellationAction) {
            Button("关闭") {
                if dirty { confirmingClose = true } else { dismiss() }
            }.disabled(busy)
        }
        ToolbarItem(placement: .confirmationAction) {
            Button {
                let recipients = fields.recipients
                guard !recipients.isEmpty else { problem = "请至少填写一个收件地址。"; return }
                guard recipients.allSatisfy({ $0.contains("@") && !$0.contains(where: \.isNewline) }) else {
                    problem = "请检查收件地址，多个邮箱请用逗号分隔。"
                    return
                }
                perform("正在核验发件账号") { try await prepareSendConfirmation() }
            } label: {
                Image(systemName: "arrow.up.circle.fill").font(.title2)
            }
            .tint(isWorkAccount ? .red : Color.brandBlue)
            .accessibilityLabel(isWorkAccount ? "以工作邮箱发送" : "发送")
            .disabled(!canSave || busy)
        }
        ToolbarItemGroup(placement: .bottomBar) {
            Button {
                perform("正在读取草稿") {
                    let data = try await session.request("/api/drafts")
                    drafts = try JSONDecoder().decode(DraftList.self, from: data).drafts
                    showingDrafts = true
                }
            } label: { Label("草稿箱", systemImage: "tray.full") }
                .disabled(busy || dirty || accounts.isEmpty)
            Spacer()
            if let progress {
                ProgressView().controlSize(.small)
                Text(progress).font(.caption)
            } else if draft != nil && !dirty {
                Label("已保存", systemImage: "checkmark").font(.caption).foregroundStyle(.secondary)
            }
            Spacer()
            Button("保存草稿") { perform("正在保存") { _ = try await save() } }
                .disabled(!canSave || busy || !dirty)
        }
    }

    @ViewBuilder private var sender: some View {
        if accounts.isEmpty {
            Button("重新加载发件账号") { Task { await loadAccounts() } }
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
                HStack {
                    Text("发件人").foregroundStyle(.secondary)
                    VStack(alignment: .leading) {
                        Text(fields.from.isEmpty ? "选择发件账号" : fields.from).lineLimit(1).minimumScaleFactor(0.7)
                        if let account {
                            HStack(spacing: 4) {
                                if !account.name.isEmpty {
                                    Text(account.name).font(.caption).foregroundStyle(.secondary)
                                }
                                if account.isWork {
                                    Text("工作邮箱")
                                        .font(.caption2.weight(.semibold))
                                        .foregroundStyle(.red)
                                        .padding(.horizontal, 5)
                                        .padding(.vertical, 1)
                                        .background(Color.red.opacity(0.12), in: Capsule())
                                }
                            }
                        }
                    }
                    Spacer()
                    Image(systemName: "chevron.up.chevron.down").font(.caption)
                }
            }
        }
    }

    private func recipient(_ title: String, _ value: Binding<String>) -> some View {
        HStack(alignment: .firstTextBaseline) {
            Text(title).foregroundStyle(.secondary).fixedSize()
            TextField("多个邮箱用逗号分隔", text: value, axis: .vertical)
                .keyboardType(.emailAddress).textInputAutocapitalization(.never).autocorrectionDisabled()
        }
    }

    private var draftList: some View {
        NavigationStack {
            List(drafts) { item in
                Button { open(item) } label: {
                    VStack(alignment: .leading, spacing: 4) {
                        Text(item.subject.isEmpty ? "无主题" : item.subject).font(.headline).lineLimit(1)
                        Text(item.account_email).font(.caption).foregroundStyle(.secondary)
                        if item.html_body.isEmpty {
                            Text(item.text_body).font(.subheadline).lineLimit(2)
                        } else {
                            Text("富文本草稿，请在网页端编辑").font(.caption)
                        }
                    }
                }
                .disabled(!item.html_body.isEmpty)
            }
            .overlay {
                if drafts.isEmpty { ContentUnavailableView("暂无草稿", systemImage: "tray") }
            }
            .navigationTitle("草稿箱")
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("取消") { showingDrafts = false }
                }
            }
        }
    }

    private struct AccountList: Decodable { let accounts: [ComposeAccount] }
    private struct DraftList: Decodable { let drafts: [ComposeDraft] }
    private struct DraftResponse: Decodable { let draft: ComposeDraft }
    private struct UploadResponse: Decodable { let attachment: ComposeFile; let content_digest: String }
    private struct RemovalResponse: Decodable { let deleted: Bool; let content_digest: String }
    private struct SendResponse: Decodable { let sent: Bool }

    private func perform(_ title: String, action: @escaping @MainActor () async throws -> Void) {
        guard !busy else { return }
        progress = title
        Task { @MainActor in
            defer { progress = nil }
            do { try await action() }
            catch WebError.response(409, _) {
                problem = "草稿或附件已在其他位置变更。请先复制未保存的文字，再从草稿箱重新打开核对。"
            }
            catch { problem = error.localizedDescription }
        }
    }

    private func fetchAccounts() async throws -> [ComposeAccount] {
        let data = try await session.request("/api/accounts")
        return try JSONDecoder().decode(AccountList.self, from: data).accounts
    }

    private func loadAccounts() async {
        guard !busy, accounts.isEmpty else { return }
        progress = "正在读取账号"
        defer { progress = nil }
        do {
            accounts = try await fetchAccounts()
            guard !accounts.isEmpty else { throw ComposeProblem("暂无发件账号，请先在网页端添加邮箱。") }
            if !initialDraftID.isEmpty && draft == nil {
                let data = try await session.request("/api/drafts/\(try path(initialDraftID))")
                let loaded = try JSONDecoder().decode(DraftResponse.self, from: data).draft
                if !loaded.html_body.isEmpty {
                    throw ComposeProblem("该草稿包含富文本 HTML 正文，请在完整网页版中编辑。")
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
        } catch { problem = error.localizedDescription }
    }

    private func select(_ item: ComposeAccount, _ identity: ComposeAccount.Identity) {
        fields.account = item.id
        fields.from = identity.email
        fields.name = identity.display_name
        fields.replyTo = identity.reply_to
    }

    private func open(_ item: ComposeDraft) {
        draft = item
        fields = ComposeFields(account: item.account_id, from: item.from_address, name: item.from_name,
                               replyTo: item.reply_to, to: item.to.map(\.formatted).joined(separator: ", "),
                               cc: item.cc.map(\.formatted).joined(separator: ", "),
                               bcc: item.bcc.map(\.formatted).joined(separator: ", "),
                               subject: item.subject, text: item.text_body, mode: item.mode,
                               inReplyTo: item.in_reply_to, references: item.references,
                               replyToMessageId: item.reply_to_message_id,
                               forwardSourceMessageId: item.forward_source_message_id)
        saved = fields
        showCopies = !item.cc.isEmpty || !item.bcc.isEmpty
        showingDrafts = false
        if accounts.first(where: { $0.id == item.account_id }) == nil {
            Task { @MainActor in
                if let refreshed = try? await fetchAccounts() {
                    accounts = refreshed
                }
            }
        }
    }

    private func path(_ id: String) throws -> String {
        guard !id.isEmpty, let encoded = id.addingPercentEncoding(withAllowedCharacters: .alphanumerics) else {
            throw ComposeProblem("草稿或附件编号无效。")
        }
        return encoded
    }

    private func verify(_ existing: ComposeDraft) async throws -> ComposeDraft {
        let data = try await session.request("/api/drafts/\(try path(existing.id))")
        let current = try JSONDecoder().decode(DraftResponse.self, from: data).draft
        guard current.content_digest == existing.content_digest,
              current.id == existing.id, current.account_id == existing.account_id,
              current.subject == existing.subject, current.text_body == existing.text_body,
              current.html_body == existing.html_body, current.from_address == existing.from_address,
              current.from_name == existing.from_name, current.reply_to == existing.reply_to,
              current.to == existing.to, current.cc == existing.cc, current.bcc == existing.bcc,
              Set(current.attachments.map(\.id)) == Set(existing.attachments.map(\.id)) else {
            throw ComposeProblem("草稿或附件已在其他位置变更。请先复制未保存的文字，再从草稿箱重新打开核对。")
        }
        return current
    }

    private func save() async throws -> ComposeDraft {
        guard canSave else { throw ComposeProblem("请选择发件账号。") }
        var endpoint = "/api/drafts"
        if let existing = draft {
            let verified = try await verify(existing)
            draft = verified
            if !dirty { return verified }
            endpoint += "/" + (try path(verified.id))
        }
        let body = try fields.payload(original: draft)
        let data = try await session.request(endpoint, method: draft == nil ? "POST" : "PUT", body: body,
                                             draftDigest: draft?.content_digest)
        let result = try JSONDecoder().decode(DraftResponse.self, from: data).draft
        let reviewedFiles = Set((draft?.attachments ?? []).map(\.id))
        draft = result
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
        var latestDraft = draft
        if let existing = draft {
            let verified = try await verify(existing)
            draft = verified
            latestDraft = verified
        }
        guard Self.resolveLiveSensitivity(accountID: fields.account, accounts: latestAccounts, draft: latestDraft) != nil else {
            throw ComposeProblem("无法确认当前发件账号的敏感级别（个人/工作邮箱），已阻止发送。请刷新账号列表后重试。")
        }
        workUpgradeNotice = false
        confirmingSend = true
    }

    private func send(confirmedWork: Bool) async throws {
        let latestAccounts = try await fetchAccounts()
        accounts = latestAccounts
        guard let latestAccount = latestAccounts.first(where: { $0.id == fields.account }) else {
            throw ComposeProblem("无法找到当前发件账号，已阻止发送。请刷新账号列表后重试。")
        }
        guard latestAccount.allowsSenderAddress(fields.from) else {
            throw ComposeProblem("发件地址不在当前账号允许的发件身份或别名域名范围内。")
        }
        guard let preSaveSensitivity = Self.resolveLiveSensitivity(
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
        guard let postSaveSensitivity = Self.resolveLiveSensitivity(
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

        let endpoint = "/api/drafts/\(try path(current.id))/send"
        // The same draft keeps its key even after closing and reopening the composer.
        let body = try JSONEncoder().encode([
            "idempotency_key": "ios-draft-" + current.id,
            "expected_content_digest": current.content_digest,
        ])
        do {
            let result = try await session.request(endpoint, method: "POST", body: body)
            guard try JSONDecoder().decode(SendResponse.self, from: result).sent else {
                throw ComposeProblem("服务器未确认发送。")
            }
            completed = true
            sent = true
        } catch {
            throw ComposeProblem("未确认发送成功，请先检查已发送邮件，避免重复发送。\n\(error.localizedDescription)")
        }
    }

    private func upload(_ urls: [URL]) async throws {
        let current = try await save()
        let endpoint = "/api/drafts/\(try path(current.id))/attachments"
        for (index, url) in urls.enumerated() {
            progress = "正在添加 \(index + 1)/\(urls.count)"
            let boundary = UUID().uuidString
            let body = try await Task.detached(priority: .userInitiated) {
                try Self.multipart(url, boundary: boundary)
            }.value
            let data = try await session.request(endpoint, method: "POST", body: body,
                                                 contentType: "multipart/form-data; boundary=\(boundary)",
                                                 draftDigest: draft?.content_digest)
            let response = try JSONDecoder().decode(UploadResponse.self, from: data)
            draft?.attachments.append(response.attachment)
            draft?.content_digest = response.content_digest
        }
    }

    private func remove(_ file: ComposeFile) async throws {
        guard let existing = draft else { return }
        let verified = try await verify(existing)
        self.draft = verified
        let endpoint = "/api/drafts/\(try path(verified.id))/attachments/\(try path(file.id))"
        let data = try await session.request(endpoint, method: "DELETE", draftDigest: verified.content_digest)
        let response = try JSONDecoder().decode(RemovalResponse.self, from: data)
        guard response.deleted else { throw ComposeProblem("未能移除附件。") }
        self.draft?.attachments.removeAll { $0.id == file.id }
        self.draft?.content_digest = response.content_digest
    }

    nonisolated private static func multipart(_ url: URL, boundary: String) throws -> Data {
        let scoped = url.startAccessingSecurityScopedResource()
        defer { if scoped { url.stopAccessingSecurityScopedResource() } }
        let handle = try FileHandle(forReadingFrom: url)
        defer { try? handle.close() }
        let limit = 25 * 1024 * 1024
        let name = url.lastPathComponent.components(separatedBy: CharacterSet.controlCharacters.union(CharacterSet(charactersIn: "\"\\"))).joined(separator: "_")
        let mime = UTType(filenameExtension: url.pathExtension)?.preferredMIMEType ?? "application/octet-stream"
        var data = Data("--\(boundary)\r\nContent-Disposition: form-data; name=\"file\"; filename=\"\(name)\"\r\nContent-Type: \(mime)\r\n\r\n".utf8)
        var count = 0
        while let chunk = try handle.read(upToCount: 64 * 1024), !chunk.isEmpty {
            count += chunk.count
            guard count <= limit else { throw ComposeProblem("附件超过 25 MB，请选择较小的文件。") }
            data.append(chunk)
        }
        data.append(Data("\r\n--\(boundary)--\r\n".utf8))
        return data
    }
}
