import SwiftUI
import UniformTypeIdentifiers

@MainActor
struct MailReader: View {
    @ObservedObject var store: MailStore
    let id: String
    @Environment(\.dismiss) private var dismiss
    @State private var item: MailItem?
    @State private var failure: String?
    @State private var loading = true
    @State private var working = false
    @State private var confirmArchive = false
    @State private var showHTML = false
    @State private var expanded = false
    @State private var draft: MailDraftSeed?
    @State private var export: MailDownload?
    @State private var fileName = ""
    @State private var saving = false
    @State private var showForwardWarning = false

    var body: some View {
        Group {
            if let item {
                content(item)
                    .toolbar { actions(item) }
                    .confirmationDialog("移出线上收件箱？", isPresented: $confirmArchive, titleVisibility: .visible) {
                        Button("确认归档并移出", role: .destructive) { archive(item) }
                    } message: { Text(archiveWarning(item)) }
                    .confirmationDialog("转发仅包含文字，原附件不会自动附加。", isPresented: $showForwardWarning,
                                        titleVisibility: .visible) {
                        Button("继续转发") { reply(item, forward: true) }
                    }
            } else if loading { ProgressView("正在读取邮件…") }
            else {
                ContentUnavailableView {
                    Label("无法打开邮件", systemImage: "envelope.badge")
                } actions: { Button("重试") { Task { await load() } } }
            }
        }
        .navigationTitle(item?.accountName ?? "邮件")
        .navigationBarTitleDisplayMode(.inline)
        .task(id: id) { if item == nil { await load() } }
        .sheet(isPresented: $showHTML) {
            NavigationStack {
                MailHTML(html: item?.sanitizedHtml ?? "")
                    .navigationTitle("原始排版").navigationBarTitleDisplayMode(.inline)
                    .toolbar { Button("完成") { showHTML = false } }
            }
        }
        .sheet(item: $draft, onDismiss: { Task { await store.load() } }) { seed in
            NativeCompose(session: store.session, seed: seed)
        }
        .fileExporter(isPresented: $saving, document: export, contentType: .data, defaultFilename: fileName) { result in
            export = nil
            if case .failure = result { failure = "未能保存文件。" }
        }
        .alert("操作未完成", isPresented: Binding(get: { failure != nil }, set: { if !$0 { failure = nil } })) {
            Button("好") {}
        } message: { Text(failure ?? "") }
    }

    private func content(_ mail: MailItem) -> some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 18) {
                Text(mail.title).font(.title2.bold()).textSelection(.enabled)
                header(mail)
                if mail.state == "ARCHIVE_REQUESTED" || mail.state == "REMOTE_REMOVING" {
                    Label("正在移出线上收件箱", systemImage: "clock").font(.footnote).foregroundStyle(.secondary)
                } else if mail.state == "REMOTE_REMOVE_FAILED" || !(mail.remoteRemoveError ?? "").isEmpty {
                    Label("移出线上收件箱失败，请在网页版查看详情。", systemImage: "exclamationmark.triangle")
                        .font(.footnote).foregroundStyle(.orange)
                }
                Divider()
                if let html = mail.sanitizedHtml, !html.isEmpty {
                    Button("查看 HTML 排版", systemImage: "doc.richtext") { showHTML = true }
                        .buttonStyle(.bordered)
                }
                if let text = mail.textBody, !text.isEmpty {
                    Text(verbatim: text).lineSpacing(5).textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                } else if let html = mail.sanitizedHtml, !html.isEmpty {
                    MailHTML(html: html).frame(height: 480).clipShape(RoundedRectangle(cornerRadius: 12))
                } else { Text("（无正文）").foregroundStyle(.secondary) }
                attachments(mail)
                related(mail)
            }.padding(20).frame(maxWidth: .infinity, alignment: .leading)
        }
        .disabled(working)
        .overlay { if working { ProgressView().padding().background(.regularMaterial, in: Capsule()) } }
    }

    private func header(_ mail: MailItem) -> some View {
        DisclosureGroup(isExpanded: $expanded) {
            VStack(alignment: .leading, spacing: 7) {
                Text("发件人　\(mail.fromText)")
                Text("收件人　\(mail.toText)")
                if let cc = mail.cc, !cc.isEmpty { Text("抄送　\(cc.map(\.address).joined(separator: ", "))") }
                Text("邮箱　\(mail.accountName)")
            }.font(.callout).textSelection(.enabled).frame(maxWidth: .infinity, alignment: .leading).padding(.top, 8)
        } label: {
            HStack {
                Text(String(mail.sender.prefix(1)).uppercased()).font(.headline).foregroundStyle(.white)
                    .frame(width: 42, height: 42).background(Color.teal.gradient, in: Circle())
                VStack(alignment: .leading, spacing: 4) {
                    Text(mail.sender).font(.headline).lineLimit(1)
                    if let date = mail.date {
                        Text(date.formatted(date: .abbreviated, time: .shortened)).font(.caption).foregroundStyle(.secondary)
                    }
                }
            }
        }
    }

    @ViewBuilder private func attachments(_ mail: MailItem) -> some View {
        if let files = mail.attachments, !files.isEmpty {
            Divider()
            Text("附件 · \(files.count)").font(.headline)
            ForEach(files) { file in
                Button {
                    download(mail.path + "/attachments/" + mailSegment(file.id), name: file.filename)
                } label: {
                    HStack {
                        Image(systemName: "doc.fill").font(.title2)
                        VStack(alignment: .leading) {
                            Text(file.filename.isEmpty ? "附件" : file.filename).lineLimit(2)
                            Text(ByteCountFormatter.string(fromByteCount: file.size, countStyle: .file))
                                .font(.caption).foregroundStyle(.secondary)
                        }
                        Spacer()
                        Image(systemName: "arrow.down.circle")
                    }.padding().background(Color(uiColor: .secondarySystemBackground), in: RoundedRectangle(cornerRadius: 14))
                }
            }
        }
    }

    @ViewBuilder private func related(_ mail: MailItem) -> some View {
        let others = (mail.thread ?? []).filter { $0.id != mail.id }
        if !others.isEmpty {
            Divider()
            Text("同一会话").font(.headline)
            ForEach(others) { message in
                NavigationLink(value: message.id) {
                    VStack(alignment: .leading, spacing: 4) {
                        Text(message.fromText).font(.subheadline.bold()).lineLimit(1)
                        Text(message.snippet).lineLimit(2).font(.callout).foregroundStyle(.secondary)
                    }.frame(maxWidth: .infinity, alignment: .leading)
                }
            }
        }
    }

    @ToolbarContentBuilder private func actions(_ mail: MailItem) -> some ToolbarContent {
        ToolbarItem(placement: .topBarTrailing) {
            Button { update(mail, star: !mail.isStarred) } label: {
                Label(mail.isStarred ? "取消星标" : "加星标", systemImage: mail.isStarred ? "star.fill" : "star")
            }.tint(mail.isStarred ? .orange : .accentColor).disabled(working)
        }
        ToolbarItemGroup(placement: .bottomBar) {
            Button { reply(mail, forward: false) } label: {
                Label("回复", systemImage: "arrowshape.turn.up.left")
            }.disabled(working)
            Spacer()
            Button {
                if mail.attachments?.isEmpty == false { showForwardWarning = true }
                else { reply(mail, forward: true) }
            } label: { Label("转发", systemImage: "arrowshape.turn.up.right") }.disabled(working)
            Spacer()
            folderMenu(mail).disabled(working)
            Spacer()
            Menu {
                Button(mail.isRead ? "标为未读" : "标为已读", systemImage: "envelope") {
                    update(mail, read: !mail.isRead)
                }
                Button("保存邮件原件", systemImage: "arrow.down.doc") { download(mail.path + "/raw", name: "邮件.eml") }
                if mail.canArchive {
                    Button(role: .destructive) { confirmArchive = true } label: {
                        Label("归档并移出线上收件箱", systemImage: "archivebox")
                    }
                }
            } label: { Label("更多", systemImage: "ellipsis.circle") }.disabled(working)
        }
    }

    private func folderMenu(_ mail: MailItem) -> some View {
        let folders = (store.nav?.folders ?? []).filter { $0.kind == "collection" }
        return Menu {
            if !folders.contains(where: { $0.path == "Collect" }) {
                Button("加入 Collect", systemImage: "bookmark") {
                    perform {
                        try await store.session.mailWrite(mail.path + "/folders", ["folder_path": "Collect"])
                        await store.load()
                        await load(markRead: false)
                    }
                }
            }
            ForEach(folders) { folder in
                let included = mail.folders?.contains { $0.id == folder.id } == true
                Button(included ? "移除副本 · " + folder.path : "复制到 · " + folder.path,
                       systemImage: included ? "minus.circle" : "folder") {
                    perform {
                        if included {
                            _ = try await store.session.request(mail.path + "/folders/" + mailSegment(folder.id), method: "DELETE")
                        } else {
                            try await store.session.mailWrite(mail.path + "/folders", ["folder_path": folder.path])
                        }
                        await store.load()
                        await load(markRead: false)
                    }
                }
            }
        } label: { Label("文件夹", systemImage: "folder") }
    }

    private func load(markRead: Bool = true) async {
        loading = true
        defer { loading = false }
        do {
            let response = try await store.session.mailGet(MailDetailResponse.self, "/api/messages/" + mailSegment(id))
            guard !Task.isCancelled, response.message.id == id else { return }
            item = response.message
            if markRead && !response.message.isRead {
                working = true
                defer { working = false }
                item = try await store.setFlag(response.message, read: true)
            }
        } catch {
            if !Task.isCancelled { failure = item == nil ? "无法读取邮件。" : "未能更新邮件，请刷新后重试。" }
        }
    }

    private func perform(_ operation: @escaping @MainActor () async throws -> Void) {
        guard !working else { return }
        working = true
        Task {
            defer { working = false }
            do { try await operation() }
            catch { failure = "无法确认操作结果，请刷新后核对。" }
        }
    }

    private func update(_ mail: MailItem, read: Bool? = nil, star: Bool? = nil) {
        perform { item = try await store.setFlag(mail, read: read, star: star) }
    }

    private func archiveWarning(_ mail: MailItem) -> String {
        switch mail.remoteRemoveMode {
        case "remove_inbox_label": return "移除上游收件箱标签，邮件仍保留在全部邮件中。"
        case "move_trash": return "上游邮件将移至废纸篓。信巢保留归档原件。"
        default: return "上游邮件可能被永久删除。信巢保留归档原件。"
        }
    }

    private func archive(_ mail: MailItem) {
        perform {
            try await store.session.mailWrite(mail.path + "/archive", ["copy_to_folder_path": "", "note": ""])
            dismiss()
            await store.load()
        }
    }

    private func reply(_ mail: MailItem, forward: Bool) {
        perform {
            let path = mail.path + "/compose-context?mode=" + (forward ? "forward" : "reply")
            let context = try await store.session.mailGet(MailReply.self, path)
            guard context.accountId == mail.accountId else { throw URLError(.badServerResponse) }
            draft = MailDraftSeed(
                account: context.accountId,
                mode: context.mode ?? (forward ? "forward" : "reply"),
                from: context.suggestedFrom?.address ?? "",
                fromName: context.suggestedFrom?.displayName ?? "",
                replyTo: context.suggestedFrom?.replyTo ?? "",
                to: forward ? "" : (context.to ?? []).map(\.formatted).joined(separator: ", "),
                cc: forward ? "" : (context.cc ?? []).map(\.formatted).joined(separator: ", "),
                subject: context.subject,
                body: context.textBody,
                inReplyTo: forward ? "" : (context.inReplyTo ?? ""),
                references: forward ? [] : (context.references ?? []),
                replyToMessageId: forward ? "" : (context.replyToMessageId ?? ""),
                forwardSourceMessageId: forward ? (context.forwardSourceMessageId ?? mail.id) : ""
            )
        }
    }

    private func download(_ path: String, name: String) {
        perform {
            let bytes = try await store.session.request(path)
            let safe = (name as NSString).lastPathComponent
            fileName = safe.isEmpty || safe.hasPrefix(".") ? "附件" : safe
            export = MailDownload(data: bytes)
            saving = true
        }
    }
}
