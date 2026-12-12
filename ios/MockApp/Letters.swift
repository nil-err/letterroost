import SwiftUI

@MainActor
struct Letters: View {
    @EnvironmentObject var model: SyncModel
    @Binding var box: Mailbox
    let archive: Bool
    @State private var account: Account?
    @State private var query = ""
    @State private var filter = "全部"
    @State private var grouping = "按月"

    private var results: [Message] {
        box.messages.filter { mail in
            guard (archive ? mail.stored : !mail.sent), mail.matches(query),
                  account == nil || mail.owner.account == account else { return false }
            switch filter {
            case "未读": return !mail.read
            case "星标": return mail.starred
            case "附件": return mail.attachment != nil
            default: return true
            }
        }
    }

    private func group(_ mail: Message) -> String {
        if mail.sent { return "已发送 · " + mail.owner.account.rawValue }
        if !archive { return "收到的邮件" }
        return grouping == "按月" ? String(mail.date.prefix(7)) : mail.owner.account.rawValue
    }

    var body: some View {
        NavigationStack {
            List {
                Picker("筛选", selection: archive ? $grouping : $filter) {
                    ForEach(archive ? ["按月", "按邮箱"] : ["全部", "未读", "星标", "附件"], id: \.self) {
                        Text($0).tag($0)
                    }
                }.pickerStyle(.segmented).listRowSeparator(.hidden)
                if !archive && !box.drafts.isEmpty {
                    DisclosureGroup("本机草稿（\(box.drafts.count)）") {
                        ForEach(box.drafts) { draft in
                            Button { box.active = draft } label: {
                                VStack(alignment: .leading) {
                                    Text(verbatim: draft.content.subject.isEmpty ? "无主题" : draft.content.subject)
                                    Text(verbatim: draft.content.to).font(.caption)
                                }
                            }
                        }
                    }
                }
                if results.isEmpty {
                    ContentUnavailableView("没有匹配的邮件", systemImage: "envelope.open")
                }
                let sections = Dictionary(grouping: results, by: group)
                ForEach(sections.keys.sorted(by: >), id: \.self) { title in
                    Section(title) {
                        ForEach(sections[title] ?? []) { mail in
                            NavigationLink(value: mail.id) { row(mail) }
                                .swipeActions(edge: .leading) {
                                    Button(mail.read ? "标为未读" : "标为已读") {
                                        toggle(mail, \.read)
                                    }.tint(.blue)
                                }
                                .swipeActions {
                                    Button(mail.starred ? "取消星标" : "星标") {
                                        toggle(mail, \.starred)
                                    }.tint(.orange)
                                }
                        }
                    }
                }
            }
            .refreshable { await model.refresh() }
            .listStyle(.plain)
            .safeAreaInset(edge: .bottom, alignment: .trailing) {
                Button { box.compose() } label: {
                    Label("写信", systemImage: "square.and.pencil").padding(6)
                }.buttonStyle(.borderedProminent).buttonBorderShape(.capsule).padding()
            }
            .navigationTitle(archive ? "归档" : "收件箱")
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Menu(account?.rawValue ?? "全部邮箱") {
                        Button("全部邮箱") { account = nil }
                        ForEach(Account.allCases, id: \.self) { item in
                            Button(item.rawValue) { account = item }
                        }
                    }
                }
            }
            .searchable(text: $query, placement: .navigationBarDrawer(displayMode: .always),
                        prompt: "搜索发件人、主题和正文")
            .navigationDestination(for: UUID.self) { id in
                if let mail = box.messages.first(where: { $0.id == id }) {
                    Reader(box: $box, mail: mail)
                }
            }
        }
    }

    private func toggle(_ mail: Message, _ flag: WritableKeyPath<Message, Bool>) {
        if let id = mail.serverID {
            model.edit(mail.owner.account) {
                try $0.enqueue(id, flag == \.read ? .read : .starred, target: !mail[keyPath: flag])
            }
            return
        }
        if let index = box.messages.firstIndex(where: { $0.id == mail.id }) {
            box.messages[index][keyPath: flag].toggle()
        }
    }

    private func row(_ mail: Message) -> some View {
        VStack(alignment: .leading, spacing: 5) {
            Text(verbatim: mail.sent ? "致 " + mail.content.to : mail.sender).font(.headline)
            Text(verbatim: mail.content.subject.isEmpty ? "无主题" : mail.content.subject).lineLimit(2)
            Text([mail.owner.account.rawValue, mail.date, mail.read ? "已读" : "未读",
                  mail.starred ? "★ 星标" : nil, mail.attachment == nil ? nil : "有附件"]
                .compactMap { $0 }.joined(separator: " · ")).font(.caption).foregroundStyle(.secondary)
            if archive { Text(mail.remote.rawValue).font(.caption) }
        }.padding(.vertical, 5)
    }
}

@MainActor
struct Reader: View {
    @EnvironmentObject var model: SyncModel
    @Binding var box: Mailbox
    let mail: Message

    var body: some View {
        List {
            Section {
                Text(verbatim: mail.content.subject.isEmpty ? "无主题" : mail.content.subject).font(.title2.bold())
                Text(verbatim: "发件人  " + mail.sender)
                Recipients(content: mail.content)
                Text("\(mail.owner.account.rawValue) · \(mail.date)")
                Text("\(mail.stored ? "已归档" : "待归档") · \(mail.remote.rawValue)")
            }
            Section {
                Text(verbatim: mail.content.body).textSelection(.enabled)
                if let name = mail.attachment {
                    Label(name + " · 仅示例文件名", systemImage: "paperclip").font(.footnote)
                }
            }
            Section {
                if let id = mail.serverID {
                    Button(mail.pinned ? "取消离线固定" : "固定供离线阅读") {
                        model.edit(mail.owner.account) { try $0.pin(id, enabled: !mail.pinned) }
                    }
                }
                if !mail.sent {
                    Button("回复") {
                        box.compose(Content(to: mail.sender, subject: "回复：" + mail.content.subject),
                                    replyingTo: mail.owner)
                    }
                }
                Button("转发正文") {
                    box.compose(Content(subject: "转发：" + mail.content.subject, body: mail.content.body),
                                replyingTo: mail.owner)
                }
            }
        }
        .navigationTitle("邮件").navigationBarTitleDisplayMode(.inline)
    }
}
