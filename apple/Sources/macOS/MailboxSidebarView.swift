import SwiftUI

/// macOS native sidebar for 3-column `NavigationSplitView`:
/// Sync errors, System boxes, Accounts (with 6pt FNV-1a dot + work shield + right-click sync),
/// and `/` path-indented Folders tree (with context menu rename/delete + New Folder).
@MainActor
public struct MailboxSidebarView: View {
    let store: MailStore
    let onSyncAccount: (MailNavigation.Account) -> Void
    let onError: (String) -> Void

    @State private var editingFolder: MailNavigation.Folder?
    @State private var deletingFolder: MailNavigation.Folder?
    @State private var showFolderEditor = false
    @State private var folderPathInput = ""

    public init(
        store: MailStore,
        onSyncAccount: @escaping (MailNavigation.Account) -> Void,
        onError: @escaping (String) -> Void
    ) {
        self.store = store
        self.onSyncAccount = onSyncAccount
        self.onError = onError
    }

    private var primaryBoxes: [MailBox] {
        var list: [MailBox] = [.inbox, .starred, .drafts, .sent, .all]
        if (store.nav?.unified["legacy_temp"] ?? 0) > 0 || store.filter.box == .legacy {
            list.append(.legacy)
        }
        return list
    }

    private var sortedFolders: [MailNavigation.Folder] {
        (store.nav?.folders ?? []).sorted { $0.path.localizedStandardCompare($1.path) == .orderedAscending }
    }

    public var body: some View {
        List {
            if !store.errorAccounts.isEmpty {
                Section("同步异常") {
                    ForEach(store.errorAccounts) { acc in
                        HStack(spacing: 6) {
                            Image(systemName: "exclamationmark.triangle.fill")
                                .foregroundStyle(DesignTokens.danger)
                            VStack(alignment: .leading, spacing: 1) {
                                Text(acc.label)
                                    .font(.caption.weight(.semibold))
                                    .foregroundStyle(DesignTokens.danger)
                                    .lineLimit(1)
                                Text(acc.syncErrorBadge)
                                    .font(.caption2)
                                    .foregroundStyle(DesignTokens.textSecondary)
                            }
                            Spacer()
                            Button {
                                onSyncAccount(acc)
                            } label: {
                                Image(systemName: "arrow.triangle.2.circlepath")
                                    .font(.caption)
                            }
                            .buttonStyle(.borderless)
                            .help("立即重试同步")
                        }
                    }
                }
            }

            Section("系统箱") {
                ForEach(primaryBoxes, id: \.self) { box in
                    sidebarBoxRow(box, count: countForBox(box))
                }
            }

            Section("邮箱账号") {
                sidebarAccountRow(nil)
                ForEach(store.nav?.accounts ?? []) { acc in
                    sidebarAccountRow(acc)
                        .contextMenu {
                            Button("立即同步此邮箱", systemImage: "arrow.triangle.2.circlepath") {
                                onSyncAccount(acc)
                            }
                        }
                }
            }

            Section("归档文件夹") {
                ForEach(sortedFolders) { folder in
                    sidebarFolderRow(folder)
                        .contextMenu {
                            if folder.kind == "collection" {
                                Button("重命名…", systemImage: "pencil") {
                                    editingFolder = folder
                                    folderPathInput = folder.path
                                    showFolderEditor = true
                                }
                                Button("删除文件夹", systemImage: "trash", role: .destructive) {
                                    deletingFolder = folder
                                }
                            }
                        }
                }

                Button {
                    editingFolder = nil
                    folderPathInput = ""
                    showFolderEditor = true
                } label: {
                    Label("新建文件夹", systemImage: "folder.badge.plus")
                        .font(.caption.weight(.medium))
                        .foregroundStyle(DesignTokens.brand)
                }
                .buttonStyle(.plain)
                .padding(.top, 2)
            }
        }
        .listStyle(.sidebar)
        .scrollContentBackground(.hidden)
        .background(DesignTokens.bgCanvas)
        .alert(editingFolder == nil ? "新建文件夹" : "重命名文件夹", isPresented: $showFolderEditor) {
            TextField("例如 Receipts/2026", text: $folderPathInput)
            Button("取消", role: .cancel) {}
            Button("保存") { saveFolder() }
                .disabled(folderPathInput.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
        }
        .confirmationDialog(
            "删除文件夹「\(deletingFolder?.path ?? "")」？",
            isPresented: Binding(get: { deletingFolder != nil }, set: { if !$0 { deletingFolder = nil } }),
            titleVisibility: .visible,
            presenting: deletingFolder
        ) { folder in
            Button("删除文件夹", role: .destructive) {
                Task {
                    do { try await store.deleteFolder(id: folder.id, path: folder.path) }
                    catch { onError(error.localizedDescription) }
                }
            }
            Button("取消", role: .cancel) {}
        } message: { folder in
            Text("对象：\(folder.path) 及其子文件夹。仅移除目录副本，归档原件保留完好。")
        }
    }

    private func sidebarBoxRow(_ box: MailBox, count: Int?) -> some View {
        let selected = store.filter.box == box
        return Button {
            var next = store.filter
            next.box = box
            if box == .drafts || box == .sent { next.unreadOnly = false }
            if box == .drafts { next.attachmentsOnly = false }
            store.selectFilter(next)
        } label: {
            HStack(spacing: 8) {
                Image(systemName: box.attributes.icon)
                    .font(.system(size: 13))
                    .foregroundStyle(selected ? DesignTokens.brand : DesignTokens.textSecondary)
                    .frame(width: 18)
                Text(box.attributes.title)
                    .font(.system(size: 13, weight: selected ? .semibold : .regular))
                    .foregroundStyle(selected ? DesignTokens.brand : DesignTokens.textPrimary)
                Spacer()
                if let count, count > 0 {
                    Text("\(count)")
                        .font(.system(size: 11, weight: .medium))
                        .foregroundStyle(DesignTokens.textSecondary)
                        .monospacedDigit()
                }
            }
            .padding(.horizontal, 8)
            .padding(.vertical, 5)
            .background(
                selected ? DesignTokens.brandSoft : Color.clear,
                in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
            )
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }

    private func sidebarAccountRow(_ account: MailNavigation.Account?) -> some View {
        let key = account?.id ?? ""
        let selected = store.filter.account == key
        let unread = account?.unreadCount ?? store.nav?.unified["inbox_unread"] ?? 0

        return Button {
            var next = store.filter
            next.account = key
            store.selectFilter(next)
        } label: {
            HStack(spacing: 8) {
                if let account {
                    AccountColorDot(accountID: account.id, size: 7)
                        .frame(width: 18)
                } else {
                    Image(systemName: "tray.2.fill")
                        .font(.system(size: 12))
                        .foregroundStyle(selected ? DesignTokens.brand : DesignTokens.textSecondary)
                        .frame(width: 18)
                }

                Text(account?.label ?? "全部邮箱")
                    .font(.system(size: 13, weight: selected ? .semibold : .regular))
                    .foregroundStyle(selected ? DesignTokens.brand : DesignTokens.textPrimary)
                    .lineLimit(1)

                if account?.isWork == true {
                    Image(systemName: "briefcase.fill")
                        .font(.system(size: 10))
                        .foregroundStyle(DesignTokens.danger)
                        .help("工作邮箱")
                }
                if account?.hasSyncError == true {
                    Image(systemName: "exclamationmark.triangle.fill")
                        .font(.system(size: 10))
                        .foregroundStyle(DesignTokens.danger)
                        .help(account?.syncErrorBadge ?? "同步异常")
                }

                Spacer()

                if unread > 0 {
                    Text("\(unread)")
                        .font(.system(size: 11, weight: .semibold))
                        .foregroundStyle(DesignTokens.textSecondary)
                        .monospacedDigit()
                }
            }
            .padding(.horizontal, 8)
            .padding(.vertical, 5)
            .background(
                selected ? DesignTokens.brandSoft : Color.clear,
                in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
            )
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }

    private func sidebarFolderRow(_ folder: MailNavigation.Folder) -> some View {
        let target = MailBox.folder(folder.path)
        let selected = store.filter.box == target

        return Button {
            var next = store.filter
            next.box = target
            store.selectFilter(next)
        } label: {
            HStack(spacing: 7) {
                Image(systemName: folder.path == "Collect" ? "bookmark.fill" : "folder")
                    .font(.system(size: 12))
                    .foregroundStyle(folder.path == "Collect" ? DesignTokens.Domain.collect : (selected ? DesignTokens.brand : DesignTokens.textSecondary))
                    .frame(width: 16)
                Text(folder.displayName)
                    .font(.system(size: 13, weight: selected ? .semibold : .regular))
                    .foregroundStyle(selected ? DesignTokens.brand : DesignTokens.textPrimary)
                    .lineLimit(1)
                Spacer()
                if folder.count > 0 {
                    Text("\(folder.count)")
                        .font(.system(size: 11))
                        .foregroundStyle(DesignTokens.textSecondary)
                        .monospacedDigit()
                }
            }
            .padding(.leading, CGFloat(folder.depth * 12) + 8)
            .padding(.trailing, 8)
            .padding(.vertical, 5)
            .background(
                selected ? DesignTokens.brandSoft : Color.clear,
                in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
            )
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }

    private func countForBox(_ box: MailBox) -> Int? {
        if !store.filter.account.isEmpty, let acc = store.account {
            switch box {
            case .inbox: return acc.unreadCount
            case .sent: return acc.sentCount
            case .all: return acc.totalCount
            default: return nil
            }
        }
        switch box {
        case .inbox: return store.nav?.unified["inbox_unread"]
        case .starred: return store.nav?.unified["starred"]
        case .drafts: return store.nav?.unified["drafts"]
        case .sent: return store.nav?.unified["sent"]
        case .all: return store.nav?.unified["all"]
        case .legacy: return store.nav?.unified["legacy_temp"]
        case .folder: return nil
        }
    }

    private func saveFolder() {
        let trimmed = folderPathInput.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        Task {
            do {
                if let editingFolder {
                    try await store.renameFolder(id: editingFolder.id, oldPath: editingFolder.path, newPath: trimmed)
                } else {
                    try await store.createFolder(path: trimmed)
                }
            } catch {
                onError(error.localizedDescription)
            }
        }
    }
}
