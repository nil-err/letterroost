import SwiftUI

@MainActor
final class MailStore: ObservableObject {
    let session: WebSession
    @Published var filter = MailFilter()
    @Published var nav: MailNavigation?
    @Published var rows: [MailItem] = []
    @Published var total = 0
    @Published var busy = false
    @Published var failure: String?
    @Published var pending = Set<String>()
    private var generation = 0
    private var offset = 0
    private var current: MailFilter?

    init(session: WebSession) { self.session = session }

    var account: MailNavigation.Account? { nav?.accounts.first { $0.id == filter.account } }
    var canLoadMore: Bool { current == filter && offset < total }

    func load(more: Bool = false, debounce: Bool = false) async {
        if more && (busy || !canLoadMore) { return }
        generation += 1
        let token = generation
        let requested = filter
        let start = more ? offset : 0
        if current != filter { rows = []; total = 0; offset = 0 }
        busy = true
        failure = nil
        defer { if token == generation { busy = false } }
        do {
            if debounce && !requested.search.isEmpty { try await Task.sleep(for: .milliseconds(320)) }
            if !more && (nav == nil || !debounce || requested.search.isEmpty) {
                let result = try await session.mailGet(MailNavigation.self, "/api/nav/tree")
                guard token == generation, !Task.isCancelled else { return }
                nav = result
                if !requested.account.isEmpty && !result.accounts.contains(where: { $0.id == requested.account }) {
                    filter = MailFilter()
                    return
                }
                if case .folder(let path) = requested.box, !result.folders.contains(where: { $0.path == path }) {
                    filter = MailFilter(account: requested.account)
                    return
                }
            }
            let result = try await session.mailGet(MailPage.self, requested.path(offset: start))
            guard token == generation, requested == filter, !Task.isCancelled else { return }
            var seen = Set(more ? rows.map(\.id) : [])
            let newRows = result.items.filter { seen.insert($0.id).inserted }
            rows = more ? rows + newRows : newRows
            total = result.total
            offset = result.items.isEmpty ? total : start + result.items.count
            current = requested
        } catch {
            if token == generation && !Task.isCancelled { failure = "无法载入邮件，请下拉刷新或重试。" }
        }
    }

    func setFlag(_ item: MailItem, read: Bool? = nil, star: Bool? = nil) async throws -> MailItem {
        guard pending.insert(item.id).inserted else { return item }
        defer { pending.remove(item.id) }
        let fields = ["is_read": read, "is_starred": star].compactMapValues { $0 }
        try await session.mailWrite(item.path + "/flags", fields)
        var updated = item
        if let read { updated.isRead = read }
        if let star { updated.isStarred = star }
        if busy && current == filter {
            await load()
            return updated
        }
        if let index = rows.firstIndex(where: { $0.id == item.id }) {
            if filter.box == .starred && star == false {
                rows.remove(at: index)
                total = max(0, total - 1)
                offset = max(0, offset - 1)
            } else {
                rows[index].isRead = updated.isRead
                rows[index].isStarred = updated.isStarred
            }
        }
        if let tree = try? await session.mailGet(MailNavigation.self, "/api/nav/tree") { nav = tree }
        return updated
    }
}

@MainActor
struct Inbox: View {
    @StateObject private var store: MailStore
    @State private var showBoxes = false
    @State private var showWeb = false
    @State private var confirmLogout = false
    @State private var compose: MailDraftSeed?
    @State private var pickSender = false
    @State private var actionError: String?
    @State private var syncQueued = false
    @State private var syncing = false
    @State private var syncBannerCollapsed = false

    init(session: WebSession) {
        _store = StateObject(wrappedValue: MailStore(session: session))
    }

    private var errorAccounts: [MailNavigation.Account] {
        (store.nav?.accounts ?? []).filter(\.hasSyncError)
    }

    var body: some View {
        NavigationStack {
            List {
                if !errorAccounts.isEmpty {
                    syncErrorBanner
                }
                if let failure = store.failure {
                    Button { Task { await store.load() } } label: {
                        Label(failure, systemImage: "arrow.clockwise")
                    }
                }
                ForEach(store.rows) { item in
                    NavigationLink(value: item.id) {
                        MailRow(item: item, unified: store.filter.account.isEmpty)
                    }
                    .disabled(store.pending.contains(item.id))
                    .swipeActions(edge: .leading) {
                        Button { flag(item, read: !item.isRead) } label: {
                            Label(item.isRead ? "标为未读" : "标为已读",
                                  systemImage: item.isRead ? "envelope.badge" : "envelope.open")
                        }.tint(.blue)
                    }
                    .swipeActions {
                        Button { flag(item, star: !item.isStarred) } label: {
                            Label(item.isStarred ? "取消星标" : "加星标",
                                  systemImage: item.isStarred ? "star.slash" : "star")
                        }.tint(.orange)
                    }
                }
                if store.busy {
                    ProgressView().frame(maxWidth: .infinity).listRowSeparator(.hidden)
                } else if store.canLoadMore {
                    Button("加载更多 · 共 \(store.total) 封") { Task { await store.load(more: true) } }
                        .frame(maxWidth: .infinity)
                }
            }
            .listStyle(.plain)
            .overlay { emptyState }
            .navigationTitle(store.filter.box.attributes.title)
            .navigationDestination(for: String.self) { id in
                MailReader(store: store, id: id)
            }
            .searchable(text: $store.filter.search, placement: .navigationBarDrawer(displayMode: .always),
                        prompt: "搜索当前邮箱范围")
            .refreshable { await store.load() }
            .toolbar { inboxTools }
            .task(id: store.filter) { await store.load(debounce: true) }
        }
        .sheet(isPresented: $showBoxes) { Mailboxes(store: store) }
        .sheet(isPresented: $showWeb, onDismiss: { Task { await store.load() } }) {
            FullWebView(session: store.session)
        }
        .sheet(item: $compose, onDismiss: { Task { await store.load() } }) { seed in
            NativeCompose(session: store.session, seed: seed)
        }
        .confirmationDialog("选择发件邮箱", isPresented: $pickSender, titleVisibility: .visible) {
            ForEach(store.nav?.accounts ?? []) { account in
                Button(account.isWork ? "\(account.email)（工作邮箱）" : account.email) {
                    compose = MailDraftSeed(account: account.id)
                }
            }
        }
        .confirmationDialog("退出信巢？", isPresented: $confirmLogout, titleVisibility: .visible) {
            Button("退出登录", role: .destructive) { Task { await store.session.logout() } }
        }
        .alert("已请求同步", isPresented: $syncQueued) {
            Button("好") {}
        } message: { Text("服务器将在后台同步此邮箱，稍后下拉刷新即可查看。") }
        .alert("操作未完成", isPresented: Binding(get: { actionError != nil }, set: { if !$0 { actionError = nil } })) {
            Button("好") {}
        } message: { Text(actionError ?? "") }
    }

    @ViewBuilder private var emptyState: some View {
        if store.rows.isEmpty && !store.busy && store.failure == nil {
            if store.nav?.accounts.isEmpty == true {
                ContentUnavailableView {
                    Label("尚未添加邮箱", systemImage: "envelope.badge")
                } actions: { Button("在完整网页版中添加", action: { showWeb = true }) }
            } else if store.filter.search.isEmpty {
                ContentUnavailableView("这里还没有邮件", systemImage: "tray",
                                       description: Text("下拉刷新，或切换邮箱和文件夹。"))
            } else { ContentUnavailableView.search(text: store.filter.search) }
        }
    }

    @ToolbarContentBuilder private var inboxTools: some ToolbarContent {
        ToolbarItem(placement: .topBarLeading) {
            Button { showBoxes = true } label: {
                HStack(spacing: 5) {
                    Image(systemName: "square.grid.2x2")
                    Text(store.account?.label ?? "全部邮箱").lineLimit(1).frame(maxWidth: 155)
                    Image(systemName: "chevron.down").font(.caption2)
                }
            }
        }
        ToolbarItem(placement: .topBarTrailing) {
            Menu {
                Button("刷新", systemImage: "arrow.clockwise") { Task { await store.load() } }
                if let account = store.account {
                    Button("同步此邮箱", systemImage: "arrow.triangle.2.circlepath") {
                        triggerSync(account)
                    }.disabled(syncing)
                }
                Button(role: .destructive) { confirmLogout = true } label: {
                    Label("退出登录", systemImage: "rectangle.portrait.and.arrow.right")
                }
            } label: { Label("更多", systemImage: "ellipsis.circle") }
        }
        ToolbarItemGroup(placement: .bottomBar) {
            Button { showWeb = true } label: {
                HStack(spacing: 5) { Image(systemName: "globe"); Text("完整网页版").font(.subheadline) }
            }
            Spacer()
            Text("\(store.total) 封").font(.caption).foregroundStyle(.secondary)
            Spacer()
            Button { store.filter.attachmentsOnly.toggle() } label: {
                Label("仅显示有附件的邮件", systemImage: store.filter.attachmentsOnly ? "paperclip.circle.fill" : "paperclip.circle")
            }
            Button {
                let accounts = store.nav?.accounts ?? []
                if let account = store.account ?? (accounts.count == 1 ? accounts.first : nil) {
                    compose = MailDraftSeed(account: account.id)
                } else { pickSender = true }
            } label: { Label("写邮件", systemImage: "square.and.pencil") }
            .disabled(store.nav?.accounts.isEmpty != false)
        }
    }

    private var syncErrorBanner: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(spacing: 6) {
                Image(systemName: "exclamationmark.triangle.fill")
                    .foregroundStyle(.red)
                if errorAccounts.count == 1, let first = errorAccounts.first {
                    Text("\(first.label) · \(first.syncErrorBadge)")
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(.red)
                        .lineLimit(1)
                } else {
                    Text("\(errorAccounts.count) 个邮箱同步异常")
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(.red)
                }
                Spacer()
                Button(syncBannerCollapsed ? "展开" : "收起") {
                    withAnimation { syncBannerCollapsed.toggle() }
                }
                .font(.caption.weight(.medium))
                .buttonStyle(.borderless)
            }
            if !syncBannerCollapsed {
                ForEach(errorAccounts) { account in
                    VStack(alignment: .leading, spacing: 6) {
                        if errorAccounts.count > 1 {
                            Text("\(account.label) · \(account.syncErrorBadge)")
                                .font(.caption.weight(.semibold))
                        }
                        Text(account.syncErrorSummary)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                        HStack(spacing: 8) {
                            Button("立即重试", systemImage: "arrow.triangle.2.circlepath") {
                                triggerSync(account)
                            }
                            .font(.caption.weight(.medium))
                            .buttonStyle(.bordered)
                            .controlSize(.small)
                            .disabled(syncing)
                            Button("去设置", systemImage: "gearshape") {
                                showWeb = true
                            }
                            .font(.caption.weight(.medium))
                            .buttonStyle(.bordered)
                            .controlSize(.small)
                        }
                    }
                    if account.id != errorAccounts.last?.id {
                        Divider()
                    }
                }
            }
        }
        .padding(10)
        .background(Color.red.opacity(0.08), in: RoundedRectangle(cornerRadius: 10))
        .listRowInsets(EdgeInsets(top: 6, leading: 12, bottom: 6, trailing: 12))
        .listRowSeparator(.hidden)
    }

    private func triggerSync(_ account: MailNavigation.Account) {
        syncing = true
        Task {
            defer { syncing = false }
            do {
                try await store.session.mailWrite("/api/accounts/" + mailSegment(account.id) + "/sync", [:])
                syncQueued = true
            } catch { actionError = "无法请求同步，请检查邮箱设置。" }
        }
    }

    private func flag(_ item: MailItem, read: Bool? = nil, star: Bool? = nil) {
        Task {
            do { _ = try await store.setFlag(item, read: read, star: star) }
            catch { actionError = "无法更新邮件标记，请刷新后重试。" }
        }
    }
}

private struct MailRow: View {
    let item: MailItem
    let unified: Bool

    var body: some View {
        HStack(alignment: .top, spacing: 9) {
            Circle().fill(item.isRead ? Color.clear : Color.accentColor)
                .frame(width: 9, height: 9).padding(.top, 7)
                .accessibilityLabel(item.isRead ? "已读" : "未读")
            VStack(alignment: .leading, spacing: 4) {
                HStack {
                    Text(item.sender).font(.headline).lineLimit(1)
                    Spacer(minLength: 2)
                    if item.isStarred { Image(systemName: "star.fill").foregroundStyle(.orange).font(.caption) }
                    if item.hasAttachments == true { Image(systemName: "paperclip").foregroundStyle(.secondary).font(.caption) }
                    if let date = item.date {
                        Text(date, style: Calendar.current.isDateInToday(date) ? .time : .date)
                            .font(.caption).foregroundStyle(.secondary).fixedSize()
                    }
                }
                Text(item.title).font(.subheadline).fontWeight(item.isRead ? .regular : .semibold).lineLimit(1)
                Text(item.snippet).font(.subheadline).foregroundStyle(.secondary).lineLimit(2)
                if unified && !item.accountName.isEmpty {
                    Text(item.accountName).font(.caption2.weight(.medium)).lineLimit(1)
                        .foregroundStyle(Color.accentColor).padding(.horizontal, 7).padding(.vertical, 3)
                        .background(Color.accentColor.opacity(0.09), in: Capsule())
                }
            }
        }.padding(.vertical, 5)
    }
}
