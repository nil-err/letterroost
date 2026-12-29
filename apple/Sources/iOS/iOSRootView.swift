import SwiftUI

private enum IOSRoute: Hashable {
    case message(String)
    case richDraft(String)
}

/// iOS single-layer `NavigationStack` shell:
/// - Top-leading account/folder capsule -> `MailboxesSheet`
/// - Top-trailing Select + More menu (Refresh / Sync / Settings / Full Web / Logout)
/// - `QuickFilterBar` + 2pt `TopProgressBar` + auto infinite pagination + 1-step swipes (`allowsFullSwipe: false` on trailing)
/// - Minimal bottom bar: sync status + total count on left, prominent Compose on right (**NO Full Web button in bottom bar**)
@MainActor
public struct iOSRootView: View {
    let store: MailStore
    let preferences: AppPreferences

    @State private var path: [IOSRoute] = []
    @State private var showMailboxes = false
    @State private var showSettings = false
    @State private var showFullWeb = false
    @State private var composeSeed: MailDraftSeed?
    @State private var pickSenderForCompose = false
    @State private var confirmLogout = false
    @State private var confirmingArchiveItem: MailItem?
    @State private var confirmBatchArchive = false
    @State private var isSelecting = false
    @State private var selectedIDs = Set<String>()
    @State private var isSyncing = false
    @State private var syncQueued = false
    @State private var actionNotice: String?

    public init(store: MailStore, preferences: AppPreferences) {
        self.store = store
        self.preferences = preferences
    }

    private var selectedItems: [MailItem] {
        store.rows.filter { selectedIDs.contains($0.id) }
    }

    private var batchPreferMarkRead: Bool {
        selectedItems.contains { !$0.isRead }
    }

    private var batchPreferStar: Bool {
        selectedItems.contains { !$0.isStarred }
    }

    private var batchArchivableCount: Int {
        selectedItems.filter(\.canArchive).count
    }

    public var body: some View {
        NavigationStack(path: $path) {
            ZStack {
                DesignTokens.bgCanvas.ignoresSafeArea()
                VStack(spacing: 0) {
                    QuickFilterBar(store: store)
                    Divider()
                    mailListView
                }
            }
            .overlay(alignment: .top) {
                TopProgressBar(isActive: store.isRefreshing)
            }
            .navigationTitle(isSelecting ? "已选 \(selectedIDs.count) 封" : store.filter.box.attributes.title)
            .navigationBarTitleDisplayMode(.inline)
            .navigationDestination(for: IOSRoute.self) { route in
                switch route {
                case .message(let id):
                    MessageReaderView(
                        store: store,
                        preferences: preferences,
                        messageID: id,
                        onSelectRelated: { relatedID in path.append(.message(relatedID)) },
                        onComposeSeed: { seed in composeSeed = seed },
                        onArchived: {
                            if !path.isEmpty { path.removeLast() }
                        }
                    )
                case .richDraft(let draftID):
                    if let summary = store.drafts.first(where: { $0.id == draftID }) {
                        RichDraftPreviewView(
                            store: store,
                            draftSummary: summary,
                            onConvertToPlainText: { seed in
                                if !path.isEmpty { path.removeLast() }
                                composeSeed = seed
                            },
                            onOpenFullWeb: { showFullWeb = true }
                        )
                    } else {
                        ContentUnavailableView("未找到该草稿", systemImage: "doc.text")
                    }
                }
            }
            .searchable(
                text: Binding(
                    get: { store.filter.search },
                    set: { nextSearch in
                        var f = store.filter
                        f.search = nextSearch
                        store.selectFilter(f, debounce: true)
                    }
                ),
                placement: .navigationBarDrawer(displayMode: .always),
                prompt: "搜索当前邮箱范围"
            )
            .toolbar { iOSToolbar }
            .environment(\.editMode, .constant(isSelecting ? .active : .inactive))
        }
        .sheet(isPresented: $showMailboxes) {
            MailboxesSheet(store: store)
                .lrSecurityOverlay()
        }
        .sheet(isPresented: $showSettings) {
            SettingsView(store: store, preferences: preferences) {
                showFullWeb = true
            }
            .lrSecurityOverlay()
        }
        .sheet(isPresented: $showFullWeb, onDismiss: { Task { await store.refresh() } }) {
            FullWebView(session: store.session)
                .lrSecurityOverlay()
        }
        .sheet(item: $composeSeed, onDismiss: { Task { await store.refresh() } }) { seed in
            ComposerView(session: store.session, seed: seed) {
                Task { await store.refresh() }
            }
            .lrSecurityOverlay()
        }
        .confirmationDialog("选择发件邮箱", isPresented: $pickSenderForCompose, titleVisibility: .visible) {
            ForEach(store.nav?.accounts ?? []) { acc in
                Button(acc.isWork ? "\(acc.email)（工作邮箱）" : acc.email) {
                    composeSeed = MailDraftSeed(account: acc.id)
                }
            }
            Button("取消", role: .cancel) {}
        }
        .confirmationDialog("退出 LetterRoost（信巢）？", isPresented: $confirmLogout, titleVisibility: .visible) {
            Button("退出登录", role: .destructive) {
                Task { await store.session.logout() }
            }
            Button("取消", role: .cancel) {}
        } message: {
            Text("将吊销本机原生会话并清空钥匙串令牌、本机只读快照缓存、联系人索引与临时附件。")
        }
        .confirmationDialog(
            "归档并移出线上收件箱？",
            isPresented: Binding(get: { confirmingArchiveItem != nil }, set: { if !$0 { confirmingArchiveItem = nil } }),
            titleVisibility: .visible,
            presenting: confirmingArchiveItem
        ) { item in
            Button("归档并移出线上收件箱", role: .destructive) {
                Task {
                    do { try await store.archive(item) }
                    catch { actionNotice = error.localizedDescription }
                }
            }
            Button("取消", role: .cancel) {}
        } message: { item in
            Text("对象：《\(item.title)》。将请求移出上游收件箱，信巢本地归档原件保留完好。")
        }
        .confirmationDialog("批量归档 \(batchArchivableCount) 封邮件？", isPresented: $confirmBatchArchive, titleVisibility: .visible) {
            Button("归档并移出线上收件箱（\(batchArchivableCount) 封）", role: .destructive) {
                performBatchArchive()
            }
            Button("取消", role: .cancel) {}
        } message: {
            Text("将把所选 \(batchArchivableCount) 封可归档邮件移出上游线上收件箱，信巢本地归档原件保留完好。")
        }
        .alert("已请求同步", isPresented: $syncQueued) {
            Button("好", role: .cancel) {}
        } message: {
            Text("服务器将在后台同步此邮箱，稍后下拉刷新即可查看。")
        }
        .alert("提示", isPresented: Binding(get: { actionNotice != nil }, set: { if !$0 { actionNotice = nil } })) {
            Button("好", role: .cancel) {}
        } message: {
            Text(actionNotice ?? "")
        }
    }

    private var mailListView: some View {
        List(selection: $selectedIDs) {
            if !store.errorAccounts.isEmpty {
                SyncErrorBanner(
                    errorAccounts: store.errorAccounts,
                    isSyncing: isSyncing,
                    onRetry: { triggerSync($0) },
                    onOpenSettings: { showSettings = true }
                )
                .listRowInsets(EdgeInsets(top: 8, leading: 16, bottom: 8, trailing: 16))
                .listRowBackground(DesignTokens.bgCanvas)
                .listRowSeparator(.hidden)
            }

            if let error = store.refreshBannerError, !store.isCurrentListEmpty {
                Button {
                    Task { await store.refresh() }
                } label: {
                    HStack(spacing: DesignTokens.Spacing.sm) {
                        Image(systemName: "exclamationmark.triangle.fill")
                            .foregroundStyle(DesignTokens.warning)
                        Text(error)
                            .font(.caption)
                            .foregroundStyle(DesignTokens.textPrimary)
                            .lineLimit(2)
                        Spacer()
                        Text("重试")
                            .font(.caption.weight(.semibold))
                            .foregroundStyle(DesignTokens.brand)
                    }
                    .padding(10)
                    .background(
                        DesignTokens.warningSoft,
                        in: RoundedRectangle(cornerRadius: DesignTokens.Radius.banner, style: .continuous)
                    )
                }
                .buttonStyle(.plain)
                .listRowBackground(DesignTokens.bgCanvas)
                .listRowSeparator(.hidden)
            }

            if store.filter.box == .drafts {
                ForEach(store.drafts) { item in
                    Button {
                        if item.hasRichHTML {
                            path.append(.richDraft(item.id))
                        } else {
                            composeSeed = MailDraftSeed(account: item.accountId, initialDraftId: item.id)
                        }
                    } label: {
                        DraftRowView(item: item)
                    }
                    .buttonStyle(.plain)
                    .listRowBackground(DesignTokens.bgSurface)
                    .swipeActions(edge: .trailing, allowsFullSwipe: false) {
                        Button(role: .destructive) {
                            Task {
                                do { try await store.deleteDraft(item) }
                                catch { actionNotice = error.localizedDescription }
                            }
                        } label: {
                            Label("删除", systemImage: "trash")
                        }
                    }
                }
            } else {
                ForEach(store.rows) { item in
                    rowCell(item)
                        .tag(item.id)
                        .listRowBackground(DesignTokens.bgSurface)
                        .listRowInsets(EdgeInsets(top: 4, leading: 16, bottom: 4, trailing: 16))
                        .onAppear {
                            store.loadMoreIfNeeded(currentItemID: item.id)
                        }
                }

                // Automatic pagination footer (no manual "Load More" button!)
                if store.isLoadingMore {
                    HStack {
                        Spacer()
                        ProgressView().controlSize(.small)
                        Spacer()
                    }
                    .listRowBackground(DesignTokens.bgCanvas)
                    .listRowSeparator(.hidden)
                } else if let loadErr = store.loadMoreError {
                    Button {
                        Task { await store.loadMore() }
                    } label: {
                        Text("加载更多失败：\(loadErr) · 点此重试")
                            .font(.caption)
                            .foregroundStyle(DesignTokens.warning)
                            .frame(maxWidth: .infinity)
                    }
                    .listRowBackground(DesignTokens.bgCanvas)
                    .listRowSeparator(.hidden)
                } else if !store.canLoadMore && store.total > 40 && !store.rows.isEmpty {
                    Text("已显示全部 \(store.total) 封邮件")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textTertiary)
                        .monospacedDigit()
                        .frame(maxWidth: .infinity)
                        .listRowBackground(DesignTokens.bgCanvas)
                        .listRowSeparator(.hidden)
                }
            }
        }
        .listStyle(.plain)
        .scrollContentBackground(.hidden)
        .background(DesignTokens.bgCanvas)
        .opacity(store.isSwitchingWithoutCache ? 0.65 : 1.0)
        .animation(.easeInOut(duration: 0.15), value: store.isSwitchingWithoutCache)
        .refreshable {
            await store.refresh()
        }
        .overlay { emptyOverlay }
    }

    @ViewBuilder
    private func rowCell(_ item: MailItem) -> some View {
        let rowContent = MailRowView(item: item, unified: store.filter.account.isEmpty)
        Group {
            if isSelecting {
                rowContent
            } else {
                NavigationLink(value: IOSRoute.message(item.id)) {
                    rowContent
                }
            }
        }
        .disabled(store.pendingMessageIDs.contains(item.id))
        .swipeActions(edge: .leading, allowsFullSwipe: true) {
            Button {
                performFlag(item, read: !item.isRead)
            } label: {
                Label(
                    item.isRead ? "未读" : "已读",
                    systemImage: item.isRead ? "envelope.badge" : "envelope.open"
                )
            }
            .tint(DesignTokens.brandFill)
        }
        // HARD RULE: trailing destructive/archive swipes MUST set `allowsFullSwipe: false`.
        .swipeActions(edge: .trailing, allowsFullSwipe: false) {
            if item.canArchive {
                Button {
                    confirmingArchiveItem = item
                } label: {
                    Label("归档", systemImage: "archivebox")
                }
                .tint(DesignTokens.Domain.archive)
            }
            Button {
                performToggleCollect(item)
            } label: {
                Label(
                    item.isInCollect ? "移出收藏" : "收藏",
                    systemImage: item.isInCollect ? "bookmark.slash" : "bookmark.fill"
                )
            }
            .tint(DesignTokens.Domain.collect)

            Button {
                performFlag(item, star: !item.isStarred)
            } label: {
                Label(
                    item.isStarred ? "取消星标" : "星标",
                    systemImage: item.isStarred ? "star.slash" : "star.fill"
                )
            }
            .tint(DesignTokens.Domain.starIcon)
        }
        .contextMenu {
            Button(item.isRead ? "标为未读" : "标为已读", systemImage: item.isRead ? "envelope.badge" : "envelope.open") {
                performFlag(item, read: !item.isRead)
            }
            Button(item.isStarred ? "取消星标" : "加星标", systemImage: item.isStarred ? "star.slash" : "star.fill") {
                performFlag(item, star: !item.isStarred)
            }
            Button(item.isInCollect ? "移出 Collect" : "收藏到 Collect", systemImage: item.isInCollect ? "bookmark.slash" : "bookmark") {
                performToggleCollect(item)
            }
            if item.canArchive {
                Divider()
                Button(role: .destructive) {
                    confirmingArchiveItem = item
                } label: {
                    Label("归档（移出线上）", systemImage: "archivebox")
                }
            }
            Divider()
            Button("选择多封", systemImage: "checkmark.circle") {
                isSelecting = true
                selectedIDs = [item.id]
            }
        }
    }

    @ViewBuilder
    private var emptyOverlay: some View {
        if store.isCurrentListEmpty {
            if store.isRefreshing && !store.hasLoadedOnce {
                ProgressView("正在载入邮箱…")
                    .foregroundStyle(DesignTokens.textSecondary)
            } else if let error = store.refreshBannerError {
                ContentUnavailableView {
                    Label("无法连接服务器", systemImage: "wifi.exclamationmark")
                } description: {
                    Text(error)
                } actions: {
                    Button("重试") { Task { await store.refresh() } }
                        .buttonStyle(.borderedProminent)
                        .tint(DesignTokens.brandFill)
                }
            } else if store.nav?.accounts.isEmpty == true {
                ContentUnavailableView {
                    Label("尚未添加邮箱", systemImage: "envelope.badge")
                } description: {
                    Text("请先在完整网页版中接入个人或工作邮箱。")
                } actions: {
                    Button("在完整网页版中添加") { showFullWeb = true }
                        .buttonStyle(.borderedProminent)
                        .tint(DesignTokens.brandFill)
                }
            } else if !store.filter.search.isEmpty || store.filter.unreadOnly || store.filter.attachmentsOnly {
                ContentUnavailableView {
                    Label("没有匹配的邮件", systemImage: "magnifyingglass")
                } description: {
                    Text("当前筛选或搜索条件下暂无结果。")
                } actions: {
                    Button("清除筛选") {
                        var next = store.filter
                        next.search = ""
                        next.unreadOnly = false
                        next.attachmentsOnly = false
                        store.selectFilter(next)
                    }
                    .buttonStyle(.bordered)
                }
            } else {
                ContentUnavailableView(
                    store.filter.box == .drafts ? "暂无草稿" : "这里还没有邮件",
                    systemImage: store.filter.box == .drafts ? "doc.text" : "tray",
                    description: Text(store.filter.box == .drafts ? "点击右下角写邮件按钮新建草稿。" : "下拉刷新，或点击左上角切换邮箱与文件夹。")
                )
            }
        }
    }

    @ToolbarContentBuilder
    private var iOSToolbar: some ToolbarContent {
        if isSelecting {
            ToolbarItem(placement: .topBarLeading) {
                Button(selectedIDs.count == store.rows.count ? "取消全选" : "全选") {
                    if selectedIDs.count == store.rows.count {
                        selectedIDs.removeAll()
                    } else {
                        selectedIDs = Set(store.rows.map(\.id))
                    }
                }
            }
            ToolbarItem(placement: .topBarTrailing) {
                Button("完成") {
                    isSelecting = false
                    selectedIDs.removeAll()
                }
                .fontWeight(.semibold)
            }
            ToolbarItemGroup(placement: .bottomBar) {
                Button(batchPreferMarkRead ? "标已读" : "标未读") {
                    performBatchFlags(isRead: batchPreferMarkRead)
                }
                .disabled(selectedIDs.isEmpty)

                Spacer()

                Button(batchPreferStar ? "加星标" : "取消星标") {
                    performBatchFlags(isStarred: batchPreferStar)
                }
                .disabled(selectedIDs.isEmpty)

                Spacer()

                Button("归档 (\(batchArchivableCount))") {
                    confirmBatchArchive = true
                }
                .foregroundStyle(batchArchivableCount > 0 ? DesignTokens.Domain.archive : DesignTokens.textTertiary)
                .disabled(batchArchivableCount == 0)
            }
        } else {
            ToolbarItem(placement: .topBarLeading) {
                Button { showMailboxes = true } label: {
                    HStack(spacing: 6) {
                        if let acc = store.account {
                            AccountColorDot(accountID: acc.id, size: 7)
                        } else {
                            Image(systemName: "tray.2.fill")
                                .font(.caption)
                                .foregroundStyle(DesignTokens.brand)
                        }
                        Text(store.account?.label ?? "全部邮箱")
                            .font(.subheadline.weight(.semibold))
                            .foregroundStyle(DesignTokens.textPrimary)
                            .lineLimit(1)
                            .frame(maxWidth: 140)
                        Image(systemName: "chevron.down")
                            .font(.caption2.weight(.semibold))
                            .foregroundStyle(DesignTokens.textSecondary)
                    }
                    .padding(.horizontal, 10)
                    .padding(.vertical, 5)
                    .background(DesignTokens.bgSubtle, in: Capsule())
                }
                .buttonStyle(.plain)
            }

            ToolbarItemGroup(placement: .topBarTrailing) {
                if store.filter.box != .drafts && !store.rows.isEmpty {
                    Button("选择") {
                        isSelecting = true
                        selectedIDs.removeAll()
                    }
                }
                Menu {
                    Button("刷新", systemImage: "arrow.clockwise") {
                        Task { await store.refresh() }
                    }
                    if let acc = store.account {
                        Button("同步「\(acc.label)」", systemImage: "arrow.triangle.2.circlepath") {
                            triggerSync(acc)
                        }
                        .disabled(isSyncing)
                    }
                    Divider()
                    Button("设置与安全中心", systemImage: "gearshape") {
                        showSettings = true
                    }
                    Button("打开完整网页版", systemImage: "globe") {
                        showFullWeb = true
                    }
                    Divider()
                    Button(role: .destructive) { confirmLogout = true } label: {
                        Label("退出登录", systemImage: "rectangle.portrait.and.arrow.right")
                    }
                } label: {
                    Label("更多", systemImage: "ellipsis.circle")
                }
            }

            // Minimal native bottom bar: sync status + total count on left, prominent Compose on right.
            // Full Web entry has been completely removed from bottom bar per redesign spec.
            ToolbarItemGroup(placement: .bottomBar) {
                VStack(alignment: .leading, spacing: 1) {
                    Text(MailDateFormatting.syncStatusText(
                        lastRefreshedAt: store.lastRefreshedAt,
                        isRefreshing: store.isRefreshing
                    ))
                    .font(.caption2.weight(.medium))
                    .foregroundStyle(DesignTokens.textSecondary)
                    .monospacedDigit()

                    Text("\(store.total) \(store.filter.box == .drafts ? "篇草稿" : "封邮件")")
                        .font(.caption2)
                        .foregroundStyle(DesignTokens.textTertiary)
                        .monospacedDigit()
                }

                Spacer()

                Button {
                    openCompose()
                } label: {
                    Label("写邮件", systemImage: "square.and.pencil")
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(DesignTokens.textOnFill)
                        .padding(.horizontal, 14)
                        .padding(.vertical, 7)
                        .background(DesignTokens.brandFill, in: Capsule())
                }
                .buttonStyle(.plain)
                .disabled(store.nav?.accounts.isEmpty != false)
            }
        }
    }

    // MARK: - Actions

    private func openCompose() {
        let accounts = store.nav?.accounts ?? []
        if let acc = store.account ?? (accounts.count == 1 ? accounts.first : nil) {
            composeSeed = MailDraftSeed(account: acc.id)
        } else if !accounts.isEmpty {
            pickSenderForCompose = true
        }
    }

    private func performFlag(_ item: MailItem, read: Bool? = nil, star: Bool? = nil) {
        Task {
            do { _ = try await store.setFlag(item, read: read, star: star) }
            catch { actionNotice = error.localizedDescription }
        }
    }

    private func performToggleCollect(_ item: MailItem) {
        Task {
            do { _ = try await store.toggleCollect(item) }
            catch { actionNotice = error.localizedDescription }
        }
    }

    private func performBatchFlags(isRead: Bool? = nil, isStarred: Bool? = nil) {
        let ids = selectedIDs
        Task {
            do {
                let summary = try await store.batchSetFlags(ids: ids, isRead: isRead, isStarred: isStarred)
                isSelecting = false
                selectedIDs.removeAll()
                if summary.hasFailures {
                    actionNotice = "已完成 \(summary.succeededCount) 封，\(summary.failedCount) 封失败（\(summary.firstError ?? "请重试")）。"
                }
            } catch {
                actionNotice = error.localizedDescription
            }
        }
    }

    private func performBatchArchive() {
        let ids = selectedIDs
        Task {
            do {
                let summary = try await store.batchArchive(ids: ids)
                isSelecting = false
                selectedIDs.removeAll()
                if summary.hasFailures {
                    actionNotice = "已归档 \(summary.succeededCount) 封，\(summary.failedCount) 封失败（\(summary.firstError ?? "请重试")）。"
                }
            } catch {
                actionNotice = error.localizedDescription
            }
        }
    }

    private func triggerSync(_ account: MailNavigation.Account) {
        isSyncing = true
        Task {
            defer { isSyncing = false }
            do {
                try await store.syncAccount(id: account.id)
                syncQueued = true
            } catch {
                actionNotice = error.localizedDescription
            }
        }
    }
}
