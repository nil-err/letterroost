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
    @State private var syncQueued = false

    private var errorAccounts: [MailNavigation.Account] {
        (store.nav?.accounts ?? []).filter(\.hasSyncError)
    }

    private var primaryBoxes: [MailBox] {
        var list: [MailBox] = [.inbox, .starred, .drafts, .sent, .all]
        if (store.nav?.unified["legacy_temp"] ?? 0) > 0 || store.filter.box == .legacy {
            list.append(.legacy)
        }
        return list
    }

    var body: some View {
        NavigationStack {
            List {
                if !errorAccounts.isEmpty {
                    Section("同步异常提醒") {
                        ForEach(errorAccounts) { account in
                            VStack(alignment: .leading, spacing: 6) {
                                HStack(spacing: 6) {
                                    Image(systemName: "exclamationmark.triangle.fill")
                                        .foregroundStyle(.red)
                                    Text(account.label).font(.subheadline.weight(.semibold))
                                    Text(account.syncErrorBadge)
                                        .font(.caption2.weight(.medium))
                                        .foregroundStyle(.red)
                                        .padding(.horizontal, 6)
                                        .padding(.vertical, 2)
                                        .background(Color.red.opacity(0.12), in: Capsule())
                                }
                                Text(account.syncErrorSummary)
                                    .font(.caption)
                                    .foregroundStyle(.secondary)
                                Button("立即重试同步", systemImage: "arrow.triangle.2.circlepath") {
                                    retrySync(account)
                                }
                                .font(.caption.weight(.medium))
                                .buttonStyle(.bordered)
                                .controlSize(.small)
                            }
                            .padding(.vertical, 4)
                        }
                    }
                }
                Section("邮箱") {
                    accountRow(nil)
                    ForEach(store.nav?.accounts ?? []) { account in accountRow(account) }
                }
                Section("邮件") {
                    ForEach(primaryBoxes, id: \.self) { box in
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
            .alert("已请求同步", isPresented: $syncQueued) {
                Button("好") {}
            } message: { Text("服务器将在后台重新同步此邮箱，稍后下拉刷新即可查看。") }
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
                Image(systemName: account == nil ? "tray.2.fill" : (account?.hasSyncError == true ? "exclamationmark.triangle.fill" : "envelope.fill"))
                    .foregroundStyle(account?.hasSyncError == true ? Color.red : Color.brandBlue)
                    .frame(width: 26)
                VStack(alignment: .leading, spacing: 2) {
                    Text(account?.label ?? "全部邮箱")
                    if let account, account.label != account.email {
                        Text(account.email).font(.caption).foregroundStyle(.secondary)
                    }
                    if let account, account.hasSyncError {
                        Text("\(account.syncErrorBadge)：\(account.syncErrorSummary)")
                            .font(.caption2)
                            .foregroundStyle(.red)
                            .lineLimit(2)
                    }
                }
                Spacer()
                if let unread = account?.unreadCount ?? store.nav?.unified["inbox_unread"], unread > 0 {
                    Text("\(unread)").font(.caption.bold()).foregroundStyle(.secondary)
                }
                if key == store.filter.account { Image(systemName: "checkmark").foregroundStyle(Color.brandBlue) }
            }.contentShape(Rectangle())
        }.buttonStyle(.plain)
    }

    private func boxRow(_ box: MailBox, count: Int?) -> some View {
        Button {
            store.filter = MailFilter(account: store.filter.account, box: box)
            dismiss()
        } label: {
            HStack {
                Image(systemName: box.attributes.icon).frame(width: 26).foregroundStyle(Color.brandBlue)
                Text(box.attributes.title)
                Spacer()
                if store.filter.account.isEmpty, let count { Text("\(count)").foregroundStyle(.secondary) }
                if store.filter.box == box { Image(systemName: "checkmark").foregroundStyle(Color.brandBlue) }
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

    private func retrySync(_ account: MailNavigation.Account) {
        busy = true
        Task {
            defer { busy = false }
            do {
                try await store.session.mailWrite("/api/accounts/" + mailSegment(account.id) + "/sync", [:])
                syncQueued = true
                await store.load()
            } catch { errorText = error.localizedDescription }
        }
    }

    private func change(_ operation: @escaping @MainActor () async throws -> Void) {
        busy = true
        Task {
            defer { busy = false }
            do {
                try await operation()
                await store.load()
            } catch { errorText = error.localizedDescription }
        }
    }
}
