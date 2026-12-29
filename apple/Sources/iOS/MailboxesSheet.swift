import SwiftUI

/// iOS mailbox & hierarchical folder switcher sheet.
@MainActor
public struct MailboxesSheet: View {
    let store: MailStore
    @Environment(\.dismiss) private var dismiss

    @State private var editingFolder: MailNavigation.Folder?
    @State private var deletingFolder: MailNavigation.Folder?
    @State private var showFolderEditor = false
    @State private var folderPathInput = ""
    @State private var isBusy = false
    @State private var errorMessage: String?
    @State private var syncQueued = false

    public init(store: MailStore) {
        self.store = store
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
        NavigationStack {
            List {
                if !store.errorAccounts.isEmpty {
                    Section("同步异常提醒") {
                        ForEach(store.errorAccounts) { account in
                            VStack(alignment: .leading, spacing: 6) {
                                HStack(spacing: 6) {
                                    Image(systemName: "exclamationmark.triangle.fill")
                                        .foregroundStyle(DesignTokens.danger)
                                    Text(account.label)
                                        .font(.subheadline.weight(.semibold))
                                        .foregroundStyle(DesignTokens.textPrimary)
                                    Text(account.syncErrorBadge)
                                        .font(.caption2.weight(.semibold))
                                        .foregroundStyle(DesignTokens.danger)
                                        .padding(.horizontal, 6)
                                        .padding(.vertical, 2)
                                        .background(DesignTokens.dangerSoft, in: Capsule())
                                }
                                Text(account.syncErrorSummary)
                                    .font(.caption)
                                    .foregroundStyle(DesignTokens.textSecondary)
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

                Section("系统箱") {
                    ForEach(primaryBoxes, id: \.self) { box in
                        boxRow(box, count: countForBox(box))
                    }
                }

                Section("邮箱账号") {
                    accountRow(nil)
                    ForEach(store.nav?.accounts ?? []) { account in
                        accountRow(account)
                    }
                }

                Section("归档文件夹") {
                    ForEach(sortedFolders) { folder in
                        folderRow(folder)
                            .swipeActions(edge: .trailing, allowsFullSwipe: false) {
                                if folder.kind == "collection" {
                                    Button("删除", role: .destructive) {
                                        deletingFolder = folder
                                    }
                                    Button("重命名") {
                                        editingFolder = folder
                                        folderPathInput = folder.path
                                        showFolderEditor = true
                                    }
                                    .tint(DesignTokens.Domain.collect)
                                }
                            }
                    }

                    Button {
                        editingFolder = nil
                        folderPathInput = ""
                        showFolderEditor = true
                    } label: {
                        Label("新建文件夹", systemImage: "folder.badge.plus")
                            .foregroundStyle(DesignTokens.brand)
                    }
                }
            }
            .scrollContentBackground(.hidden)
            .background(DesignTokens.bgCanvas)
            .disabled(isBusy)
            .navigationTitle("邮箱与文件夹")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) {
                    Button("完成") { dismiss() }
                }
            }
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
                    runFolderMutation {
                        try await store.deleteFolder(id: folder.id, path: folder.path)
                    }
                }
                Button("取消", role: .cancel) {}
            } message: { folder in
                Text("对象：\(folder.path) 及其子文件夹。将仅移除目录副本，本地归档原件保留完好。")
            }
            .alert("已请求同步", isPresented: $syncQueued) {
                Button("好", role: .cancel) {}
            } message: {
                Text("服务器将在后台同步此邮箱，稍后刷新即可查看。")
            }
            .alert("操作未完成", isPresented: Binding(get: { errorMessage != nil }, set: { if !$0 { errorMessage = nil } })) {
                Button("好", role: .cancel) {}
            } message: {
                Text(errorMessage ?? "")
            }
        }
    }

    private func accountRow(_ account: MailNavigation.Account?) -> some View {
        let key = account?.id ?? ""
        let isSelected = store.filter.account == key
        let unread = account?.unreadCount ?? store.nav?.unified["inbox_unread"] ?? 0

        return Button {
            var next = store.filter
            next.account = key
            store.selectFilter(next)
            dismiss()
        } label: {
            HStack(spacing: DesignTokens.Spacing.md) {
                if let account {
                    AccountColorDot(accountID: account.id, size: 8)
                        .frame(width: 22)
                } else {
                    Image(systemName: "tray.2.fill")
                        .foregroundStyle(DesignTokens.brand)
                        .frame(width: 22)
                }

                VStack(alignment: .leading, spacing: 2) {
                    HStack(spacing: 5) {
                        Text(account?.label ?? "全部邮箱")
                            .font(.subheadline.weight(isSelected ? .semibold : .regular))
                            .foregroundStyle(DesignTokens.textPrimary)
                        if account?.isWork == true {
                            Image(systemName: "briefcase.fill")
                                .font(.caption2)
                                .foregroundStyle(DesignTokens.danger)
                                .accessibilityLabel("工作邮箱")
                        }
                        if account?.hasSyncError == true {
                            Image(systemName: "exclamationmark.triangle.fill")
                                .font(.caption2)
                                .foregroundStyle(DesignTokens.danger)
                        }
                    }
                    if let account, account.label != account.email {
                        Text(account.email)
                            .font(.caption)
                            .foregroundStyle(DesignTokens.textSecondary)
                            .lineLimit(1)
                    }
                }

                Spacer()

                if unread > 0 {
                    Text("\(unread)")
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(DesignTokens.textSecondary)
                        .monospacedDigit()
                }
                if isSelected {
                    Image(systemName: "checkmark")
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(DesignTokens.brand)
                }
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }

    private func boxRow(_ box: MailBox, count: Int?) -> some View {
        let isSelected = store.filter.box == box
        return Button {
            var next = store.filter
            next.box = box
            if box == .drafts || box == .sent {
                next.unreadOnly = false
            }
            if box == .drafts {
                next.attachmentsOnly = false
            }
            store.selectFilter(next)
            dismiss()
        } label: {
            HStack(spacing: DesignTokens.Spacing.md) {
                Image(systemName: box.attributes.icon)
                    .foregroundStyle(isSelected ? DesignTokens.brand : DesignTokens.textSecondary)
                    .frame(width: 22)
                Text(box.attributes.title)
                    .font(.subheadline.weight(isSelected ? .semibold : .regular))
                    .foregroundStyle(DesignTokens.textPrimary)
                Spacer()
                if let count, count > 0 {
                    Text("\(count)")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textSecondary)
                        .monospacedDigit()
                }
                if isSelected {
                    Image(systemName: "checkmark")
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(DesignTokens.brand)
                }
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }

    private func folderRow(_ folder: MailNavigation.Folder) -> some View {
        let targetBox = MailBox.folder(folder.path)
        let isSelected = store.filter.box == targetBox
        return Button {
            var next = store.filter
            next.box = targetBox
            store.selectFilter(next)
            dismiss()
        } label: {
            HStack(spacing: DesignTokens.Spacing.sm) {
                Image(systemName: folder.path == "Collect" ? "bookmark.fill" : "folder")
                    .foregroundStyle(folder.path == "Collect" ? DesignTokens.Domain.collect : DesignTokens.brand)
                    .frame(width: 22)
                Text(folder.displayName)
                    .font(.subheadline.weight(isSelected ? .semibold : .regular))
                    .foregroundStyle(DesignTokens.textPrimary)
                    .lineLimit(1)
                Spacer()
                if folder.count > 0 {
                    Text("\(folder.count)")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textSecondary)
                        .monospacedDigit()
                }
                if isSelected {
                    Image(systemName: "checkmark")
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(DesignTokens.brand)
                }
            }
            .padding(.leading, CGFloat(folder.depth * 14))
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
        runFolderMutation {
            if let editingFolder {
                try await store.renameFolder(id: editingFolder.id, oldPath: editingFolder.path, newPath: trimmed)
            } else {
                try await store.createFolder(path: trimmed)
            }
        }
    }

    private func retrySync(_ account: MailNavigation.Account) {
        isBusy = true
        Task {
            defer { isBusy = false }
            do {
                try await store.syncAccount(id: account.id)
                syncQueued = true
            } catch {
                errorMessage = error.localizedDescription
            }
        }
    }

    private func runFolderMutation(_ block: @escaping @MainActor () async throws -> Void) {
        isBusy = true
        Task {
            defer { isBusy = false }
            do { try await block() }
            catch { errorMessage = error.localizedDescription }
        }
    }
}
