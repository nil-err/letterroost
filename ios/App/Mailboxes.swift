import SwiftUI

@MainActor
struct Mailboxes: View {
    @ObservedObject var store: MailStore
    @Environment(\.dismiss) private var dismiss
    @State private var editing: MailNavigation.Folder?
    @State private var removing: MailNavigation.Folder?
    @State private var showEditor = false
    @State private var path = ""
    @State private var busy = false
    @State private var errorText: String?

    var body: some View {
        NavigationStack {
            List {
                Section("邮箱") {
                    accountRow(nil)
                    ForEach(store.nav?.accounts ?? []) { account in accountRow(account) }
                }
                Section("邮件") {
                    ForEach([MailBox.inbox, .starred, .sent, .all, .legacy], id: \.self) { box in
                        boxRow(box, count: store.nav?.unified[box.attributes.key])
                    }
                }
                Section("文件夹") {
                    ForEach(store.nav?.folders ?? []) { folder in
                        boxRow(.folder(folder.path), count: folder.count)
                            .swipeActions(allowsFullSwipe: false) {
                                if folder.kind == "collection" {
                                    Button("删除", role: .destructive) { removing = folder }
                                    Button("重命名") {
                                        editing = folder
                                        path = folder.path
                                        showEditor = true
                                    }.tint(.indigo)
                                }
                            }
                    }
                    Button("新建文件夹", systemImage: "folder.badge.plus") {
                        editing = nil
                        path = ""
                        showEditor = true
                    }
                }
            }
            .disabled(busy)
            .navigationTitle("邮箱与文件夹").navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) {
                    Button("完成") { dismiss() }
                }
            }
            .alert(editing == nil ? "新建文件夹" : "重命名文件夹", isPresented: $showEditor) {
                TextField("文件夹路径", text: $path)
                Button("取消", role: .cancel) {}
                Button("保存") { saveFolder() }.disabled(path.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
            .alert("删除文件夹？", isPresented: Binding(get: { removing != nil }, set: { if !$0 { removing = nil } }),
                   presenting: removing) { folder in
                Button("取消", role: .cancel) {}
                Button("删除", role: .destructive) {
                    change {
                        _ = try await store.session.request("/api/folders/" + mailSegment(folder.id), method: "DELETE")
                        resetSelection(folder)
                    }
                }
            } message: { folder in
                Text("将删除“\(folder.path)”及子文件夹中的所有副本，归档原件保留。")
            }
            .alert("文件夹操作失败", isPresented: Binding(get: { errorText != nil }, set: { if !$0 { errorText = nil } })) {
                Button("好") {}
            } message: { Text(errorText ?? "") }
        }
    }

    private func accountRow(_ account: MailNavigation.Account?) -> some View {
        let key = account?.id ?? ""
        return Button {
            store.filter = MailFilter(account: key, box: store.filter.box)
            dismiss()
        } label: {
            HStack {
                Image(systemName: account == nil ? "tray.2.fill" : "envelope.fill")
                    .foregroundStyle(Color.accentColor).frame(width: 26)
                VStack(alignment: .leading) {
                    Text(account?.label ?? "全部邮箱")
                    if let account, account.label != account.email {
                        Text(account.email).font(.caption).foregroundStyle(.secondary)
                    }
                }
                Spacer()
                if let unread = account?.unreadCount ?? store.nav?.unified["inbox_unread"], unread > 0 {
                    Text("\(unread)").font(.caption.bold()).foregroundStyle(.secondary)
                }
                if key == store.filter.account { Image(systemName: "checkmark").foregroundStyle(Color.accentColor) }
            }.contentShape(Rectangle())
        }.buttonStyle(.plain)
    }

    private func boxRow(_ box: MailBox, count: Int?) -> some View {
        Button {
            store.filter = MailFilter(account: store.filter.account, box: box)
            dismiss()
        } label: {
            HStack {
                Image(systemName: box.attributes.icon).frame(width: 26).foregroundStyle(Color.accentColor)
                Text(box.attributes.title)
                Spacer()
                if store.filter.account.isEmpty, let count { Text("\(count)").foregroundStyle(.secondary) }
                if store.filter.box == box { Image(systemName: "checkmark").foregroundStyle(Color.accentColor) }
            }.contentShape(Rectangle())
        }.buttonStyle(.plain)
    }

    private func resetSelection(_ folder: MailNavigation.Folder) {
        if case .folder(let selected) = store.filter.box,
           selected == folder.path || selected.hasPrefix(folder.path + "/") {
            store.filter.box = .inbox
        }
    }

    private func saveFolder() {
        let fields = ["path": path.trimmingCharacters(in: .whitespacesAndNewlines)]
        change {
            if let editing {
                try await store.session.mailWrite("/api/folders/" + mailSegment(editing.id), fields, method: "PATCH")
                resetSelection(editing)
            } else {
                try await store.session.mailWrite("/api/folders", fields)
            }
        }
    }

    private func change(_ operation: @escaping @MainActor () async throws -> Void) {
        busy = true
        Task {
            defer { busy = false }
            do {
                try await operation()
                await store.load()
            } catch { errorText = "请检查文件夹名称和连接，刷新后重试。" }
        }
    }
}
