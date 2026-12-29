import AppKit
import SwiftUI

/// macOS 3-column `NavigationSplitView` desktop workspace:
/// - Column 1: `MailboxSidebarView` (accounts + work shields + system boxes + `/` folder tree)
/// - Column 2: Compact multi-select mail/draft list + `QuickFilterBar` + 2pt `TopProgressBar` + infinite scroll
/// - Column 3: Reader / RichDraftPreview / Batch Action Detail / Shortcut empty state
/// - Complete menu shortcuts (`⌘N`, `⌘R`, `⌘⇧R`, `⌘⇧F`, `⌘⇧U`, `⌘⇧L`, `⌘⌥R`, `⌘K`, `⌘F`)
///   + focus-isolated single-key shortcuts (`E` Archive with confirmation, `/` Focus search)
@MainActor
public struct MacRootView: View {
    let store: MailStore
    let preferences: AppPreferences
    let commandRouter: MacCommandRouter
    let composeWindows: ComposeWindowManager

    @Environment(\.openWindow) private var openWindow
    @Environment(\.lrSecurityOverlayState) private var securityOverlay
    @State private var selectedIDs = Set<String>()
    @State private var showQuickSwitcher = false
    @State private var showFullWeb = false
    @State private var confirmArchiveSingle: MailItem?
    @State private var confirmArchiveBatch = false
    @State private var searchFocused = false
    @State private var isSyncing = false
    @State private var notice: String?
    @State private var keyMonitor: Any?

    public init(
        store: MailStore,
        preferences: AppPreferences,
        commandRouter: MacCommandRouter,
        composeWindows: ComposeWindowManager
    ) {
        self.store = store
        self.preferences = preferences
        self.commandRouter = commandRouter
        self.composeWindows = composeWindows
    }

    private var selectedMessages: [MailItem] {
        store.rows.filter { selectedIDs.contains($0.id) }
    }

    private var singleSelectedMessage: MailItem? {
        guard store.filter.box != .drafts, selectedIDs.count == 1, let id = selectedIDs.first else { return nil }
        return store.rows.first(where: { $0.id == id })
    }

    private var singleSelectedDraft: MailDraftSummary? {
        guard store.filter.box == .drafts, selectedIDs.count == 1, let id = selectedIDs.first else { return nil }
        return store.drafts.first(where: { $0.id == id })
    }

    public var body: some View {
        NavigationSplitView {
            MailboxSidebarView(
                store: store,
                onSyncAccount: { triggerSync($0) },
                onError: { notice = $0 }
            )
            .navigationSplitViewColumnWidth(min: 205, ideal: 230, max: 280)
        } content: {
            VStack(spacing: 0) {
                QuickFilterBar(store: store)
                Divider()
                middleListColumn
            }
            .background(DesignTokens.bgCanvas)
            .overlay(alignment: .top) {
                TopProgressBar(isActive: store.isRefreshing)
            }
            .navigationSplitViewColumnWidth(min: 320, ideal: 365, max: 460)
            .navigationTitle(store.filter.box.attributes.title)
            .searchable(
                text: Binding(
                    get: { store.filter.search },
                    set: { q in
                        var f = store.filter
                        f.search = q
                        store.selectFilter(f, debounce: true)
                    }
                ),
                isPresented: $searchFocused,
                placement: .toolbar,
                prompt: "搜索邮件 (/ 或 ⌘F)"
            )
        } detail: {
            detailColumn
                .frame(minWidth: 460, maxWidth: .infinity, maxHeight: .infinity)
                .background(DesignTokens.bgCanvas)
        }
        .toolbar { macToolbar }
        .sheet(isPresented: $showQuickSwitcher) {
            MacQuickSwitcherSheet(store: store)
                .lrSecurityOverlay()
        }
        .sheet(isPresented: $showFullWeb, onDismiss: { Task { await store.refresh() } }) {
            FullWebView(session: store.session)
                .lrSecurityOverlay()
        }
        .confirmationDialog(
            "归档并移出线上收件箱？",
            isPresented: Binding(get: { confirmArchiveSingle != nil }, set: { if !$0 { confirmArchiveSingle = nil } }),
            titleVisibility: .visible,
            presenting: confirmArchiveSingle
        ) { item in
            Button("归档并移出线上收件箱", role: .destructive) {
                Task {
                    do {
                        try await store.archive(item)
                        selectedIDs.remove(item.id)
                    } catch {
                        notice = error.localizedDescription
                    }
                }
            }
            Button("取消", role: .cancel) {}
        } message: { item in
            Text("对象：《\(item.title)》。将移出上游线上收件箱，信巢本地归档原件保留完好。")
        }
        .confirmationDialog(
            "批量归档 \(selectedMessages.filter(\.canArchive).count) 封邮件？",
            isPresented: $confirmArchiveBatch,
            titleVisibility: .visible
        ) {
            Button("归档并移出线上收件箱", role: .destructive) {
                performBatchArchive()
            }
            Button("取消", role: .cancel) {}
        } message: {
            Text("将把所选 \(selectedMessages.filter(\.canArchive).count) 封可归档邮件移出上游线上收件箱，信巢本地归档原件保留完好。")
        }
        .alert("提示", isPresented: Binding(get: { notice != nil }, set: { if !$0 { notice = nil } })) {
            Button("好", role: .cancel) {}
        } message: {
            Text(notice ?? "")
        }
        .onAppear {
            wireCommands()
            installSingleKeyMonitor()
        }
        .onDisappear {
            removeSingleKeyMonitor()
        }
        .onChange(of: selectedIDs) { _, _ in
            updateCommandAvailability()
        }
        .onChange(of: store.filter) { _, _ in
            selectedIDs.removeAll()
            updateCommandAvailability()
        }
    }

    private var middleListColumn: some View {
        List(selection: $selectedIDs) {
            if let error = store.refreshBannerError, !store.isCurrentListEmpty {
                Button {
                    Task { await store.refresh() }
                } label: {
                    HStack(spacing: 6) {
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
                    .padding(8)
                    .background(
                        DesignTokens.warningSoft,
                        in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                    )
                }
                .buttonStyle(.plain)
                .listRowSeparator(.hidden)
            }

            if store.filter.box == .drafts {
                ForEach(store.drafts) { draft in
                    DraftRowView(item: draft, isCompactDesktop: true)
                        .tag(draft.id)
                        .contextMenu {
                            if !draft.hasRichHTML {
                                Button("在独立窗口编辑", systemImage: "square.and.pencil") {
                                    openComposeWindow(MailDraftSeed(account: draft.accountId, initialDraftId: draft.id))
                                }
                            }
                            Button("删除草稿", systemImage: "trash", role: .destructive) {
                                Task {
                                    do {
                                        try await store.deleteDraft(draft)
                                        selectedIDs.remove(draft.id)
                                    } catch { notice = error.localizedDescription }
                                }
                            }
                        }
                }
            } else {
                ForEach(store.rows) { item in
                    MailRowView(item: item, unified: store.filter.account.isEmpty, isCompactDesktop: true)
                        .tag(item.id)
                        .onAppear {
                            store.loadMoreIfNeeded(currentItemID: item.id)
                        }
                        .swipeActions(edge: .leading, allowsFullSwipe: true) {
                            Button {
                                performFlag(item, read: !item.isRead)
                            } label: {
                                Label(item.isRead ? "未读" : "已读", systemImage: item.isRead ? "envelope.badge" : "envelope.open")
                            }
                            .tint(DesignTokens.brandFill)
                        }
                        .swipeActions(edge: .trailing, allowsFullSwipe: false) {
                            if item.canArchive {
                                Button {
                                    confirmArchiveSingle = item
                                } label: {
                                    Label("归档", systemImage: "archivebox")
                                }
                                .tint(DesignTokens.Domain.archive)
                            }
                            Button {
                                performToggleCollect(item)
                            } label: {
                                Label(item.isInCollect ? "移出收藏" : "收藏", systemImage: item.isInCollect ? "bookmark.slash" : "bookmark.fill")
                            }
                            .tint(DesignTokens.Domain.collect)
                            Button {
                                performFlag(item, star: !item.isStarred)
                            } label: {
                                Label(item.isStarred ? "取消星标" : "星标", systemImage: item.isStarred ? "star.slash" : "star.fill")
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
                            Divider()
                            Button("回复", systemImage: "arrowshape.turn.up.left") {
                                triggerComposeReply(for: item, mode: "reply")
                            }
                            if item.canArchive {
                                Divider()
                                Button("归档（移出线上）", systemImage: "archivebox", role: .destructive) {
                                    confirmArchiveSingle = item
                                }
                            }
                        }
                }

                if store.isLoadingMore {
                    HStack {
                        Spacer()
                        ProgressView().controlSize(.small)
                        Spacer()
                    }
                    .listRowSeparator(.hidden)
                } else if let loadErr = store.loadMoreError {
                    Button("加载更多失败：\(loadErr) · 点击重试") {
                        Task { await store.loadMore() }
                    }
                    .font(.caption)
                    .foregroundStyle(DesignTokens.warning)
                    .listRowSeparator(.hidden)
                } else if !store.canLoadMore && store.total > 40 && !store.rows.isEmpty {
                    Text("已显示全部 \(store.total) 封邮件")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.textTertiary)
                        .monospacedDigit()
                        .frame(maxWidth: .infinity, alignment: .center)
                        .listRowSeparator(.hidden)
                }
            }
        }
        .listStyle(.inset)
        .scrollContentBackground(.hidden)
        .background(DesignTokens.bgSurface)
        .opacity(store.isSwitchingWithoutCache ? 0.65 : 1.0)
        .overlay { listEmptyOverlay }
    }

    @ViewBuilder
    private var detailColumn: some View {
        if store.filter.box == .drafts, let draft = singleSelectedDraft {
            if draft.hasRichHTML {
                RichDraftPreviewView(
                    session: store.session,
                    draftSummary: draft,
                    onConvertToPlainText: { seed in
                        openComposeWindow(seed)
                    },
                    onOpenFullWeb: { showFullWeb = true }
                )
                .id(draft.id)
            } else {
                VStack(spacing: DesignTokens.Spacing.lg) {
                    Image(systemName: "doc.text.fill")
                        .font(.system(size: 36))
                        .foregroundStyle(DesignTokens.brand)
                    Text(draft.title)
                        .font(.title3.weight(.semibold))
                        .foregroundStyle(DesignTokens.textPrimary)
                    Text("收件人：\(draft.recipientSummary)")
                        .font(.footnote)
                        .foregroundStyle(DesignTokens.textSecondary)
                    Button {
                        openComposeWindow(MailDraftSeed(account: draft.accountId, initialDraftId: draft.id))
                    } label: {
                        Text("在独立写信窗口继续编辑")
                            .font(.subheadline.weight(.semibold))
                            .foregroundStyle(DesignTokens.textOnFill)
                            .padding(.horizontal, 18)
                            .padding(.vertical, 9)
                            .background(
                                DesignTokens.brandFill,
                                in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                            )
                    }
                    .buttonStyle(.plain)
                }
                .padding(DesignTokens.Spacing.xxl)
            }
        } else if selectedIDs.count >= 2 && store.filter.box != .drafts {
            macBatchDetailPane
        } else if let selected = singleSelectedMessage {
            MessageReaderView(
                store: store,
                preferences: preferences,
                messageID: selected.id,
                onSelectRelated: { relatedID in
                    selectedIDs = [relatedID]
                },
                onComposeSeed: { seed in
                    openComposeWindow(seed)
                },
                onArchived: {
                    selectedIDs.remove(selected.id)
                }
            )
            .id(selected.id)
        } else {
            VStack(spacing: DesignTokens.Spacing.lg) {
                Image(systemName: "envelope.open")
                    .font(.system(size: 40))
                    .foregroundStyle(DesignTokens.textTertiary)
                Text("选择一封邮件开始阅读")
                    .font(.headline)
                    .foregroundStyle(DesignTokens.textSecondary)
                VStack(alignment: .leading, spacing: 6) {
                    shortcutHint("⌘N", "新建邮件")
                    shortcutHint("⌘K", "快速切换邮箱与文件夹")
                    shortcutHint("⌘F / /", "搜索邮件")
                    shortcutHint("⌘R / ⌘⇧R / ⌘⇧F", "回复 / 全部回复 / 转发")
                    shortcutHint("⌘⇧U / ⌘⇧L / E", "标已读 / 星标 / 归档")
                    shortcutHint("⌘,", "打开设置与安全中心")
                }
                .padding(DesignTokens.Spacing.lg)
                .lrCardChrome()
            }
            .padding(DesignTokens.Spacing.xxl)
        }
    }

    private func shortcutHint(_ keys: String, _ desc: String) -> some View {
        HStack(spacing: DesignTokens.Spacing.md) {
            Text(keys)
                .font(.caption.monospaced().weight(.semibold))
                .foregroundStyle(DesignTokens.brand)
                .frame(width: 112, alignment: .trailing)
            Text(desc)
                .font(.caption)
                .foregroundStyle(DesignTokens.textSecondary)
        }
    }

    private var macBatchDetailPane: some View {
        let unreadCount = selectedMessages.filter { !$0.isRead }.count
        let archivableCount = selectedMessages.filter(\.canArchive).count

        return VStack(spacing: DesignTokens.Spacing.lg) {
            Image(systemName: "checkmark.circle.badge.questionmark")
                .font(.system(size: 36))
                .foregroundStyle(DesignTokens.brand)
            Text("已选中 \(selectedMessages.count) 封邮件")
                .font(.title3.weight(.bold))
                .foregroundStyle(DesignTokens.textPrimary)
                .monospacedDigit()
            Text("其中 \(unreadCount) 封未读，\(archivableCount) 封可归档移出线上收件箱")
                .font(.footnote)
                .foregroundStyle(DesignTokens.textSecondary)
                .monospacedDigit()

            HStack(spacing: DesignTokens.Spacing.sm) {
                Button("标为已读") { performBatchFlags(isRead: true) }
                    .buttonStyle(.bordered)
                Button("标为未读") { performBatchFlags(isRead: false) }
                    .buttonStyle(.bordered)
                Button("加星标") { performBatchFlags(isStarred: true) }
                    .buttonStyle(.bordered)
                Button("取消星标") { performBatchFlags(isStarred: false) }
                    .buttonStyle(.bordered)
            }

            if archivableCount > 0 {
                Button {
                    confirmArchiveBatch = true
                } label: {
                    Label("归档并移出线上收件箱（\(archivableCount) 封）", systemImage: "archivebox")
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(DesignTokens.textOnFill)
                        .padding(.horizontal, 16)
                        .padding(.vertical, 9)
                        .background(
                            DesignTokens.Domain.archive,
                            in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                        )
                }
                .buttonStyle(.plain)
            }
        }
        .padding(DesignTokens.Spacing.xxl)
    }

    @ViewBuilder
    private var listEmptyOverlay: some View {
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
                }
            } else if !store.filter.search.isEmpty || store.filter.unreadOnly || store.filter.attachmentsOnly {
                ContentUnavailableView {
                    Label("没有匹配的邮件", systemImage: "magnifyingglass")
                } actions: {
                    Button("清除筛选") {
                        var next = store.filter
                        next.search = ""
                        next.unreadOnly = false
                        next.attachmentsOnly = false
                        store.selectFilter(next)
                    }
                }
            } else {
                ContentUnavailableView(
                    store.filter.box == .drafts ? "暂无草稿" : "这里还没有邮件",
                    systemImage: store.filter.box == .drafts ? "doc.text" : "tray"
                )
            }
        }
    }

    @ToolbarContentBuilder
    private var macToolbar: some ToolbarContent {
        ToolbarItemGroup(placement: .navigation) {
            Button {
                showQuickSwitcher = true
            } label: {
                Label("快速跳转", systemImage: "command")
            }
            .help("快速切换邮箱与文件夹 (⌘K)")
        }

        ToolbarItemGroup(placement: .primaryAction) {
            Button {
                openComposeWindow(MailDraftSeed(account: store.filter.account))
            } label: {
                Label("写邮件", systemImage: "square.and.pencil")
            }
            .help("新建邮件 (⌘N)")
            .disabled(store.nav?.accounts.isEmpty != false)

            Button {
                Task { await store.refresh() }
            } label: {
                Label("刷新", systemImage: "arrow.clockwise")
            }
            .help("刷新当前列表 (⌘⌥R)")

            if let acc = store.account {
                Button {
                    triggerSync(acc)
                } label: {
                    Label("同步", systemImage: "arrow.triangle.2.circlepath")
                }
                .disabled(isSyncing)
                .help("立即同步「\(acc.label)」")
            }

            Menu {
                Button("打开完整网页版", systemImage: "globe") { showFullWeb = true }
                Divider()
                Button("退出登录", systemImage: "rectangle.portrait.and.arrow.right", role: .destructive) {
                    Task { await store.session.logout() }
                }
            } label: {
                Label("更多", systemImage: "ellipsis.circle")
            }
        }
    }

    // MARK: - Command Wiring & Focus-Isolated Single-Key Shortcuts

    private func wireCommands() {
        commandRouter.onComposeNew = {
            openComposeWindow(MailDraftSeed(account: store.filter.account))
        }
        commandRouter.onRefresh = {
            Task { await store.refresh() }
        }
        commandRouter.onQuickSwitcher = {
            showQuickSwitcher = true
        }
        commandRouter.onFocusSearch = {
            searchFocused = true
        }
        commandRouter.onReply = {
            if let mail = singleSelectedMessage { triggerComposeReply(for: mail, mode: "reply") }
        }
        commandRouter.onReplyAll = {
            if let mail = singleSelectedMessage { triggerComposeReply(for: mail, mode: "reply_all") }
        }
        commandRouter.onForward = {
            if let mail = singleSelectedMessage { triggerComposeReply(for: mail, mode: "forward") }
        }
        commandRouter.onToggleRead = {
            let items = selectedMessages
            guard !items.isEmpty else { return }
            let targetRead = items.contains { !$0.isRead }
            if items.count == 1, let first = items.first {
                performFlag(first, read: targetRead)
            } else {
                performBatchFlags(isRead: targetRead)
            }
        }
        commandRouter.onToggleStar = {
            let items = selectedMessages
            guard !items.isEmpty else { return }
            let targetStar = items.contains { !$0.isStarred }
            if items.count == 1, let first = items.first {
                performFlag(first, star: targetStar)
            } else {
                performBatchFlags(isStarred: targetStar)
            }
        }
        commandRouter.onArchive = {
            triggerArchiveShortcut()
        }
        updateCommandAvailability()
    }

    private func updateCommandAvailability() {
        commandRouter.canOperateOnSelection = !selectedMessages.isEmpty
        commandRouter.canOperateOnSingleMessage = singleSelectedMessage != nil
        commandRouter.canArchiveSelection = selectedMessages.contains(where: \.canArchive)
    }

    /// Focus-isolated single-key shortcuts (`/` focus search, `E` archive with confirmation).
    /// NEVER intercepts typing when an `NSTextView` / `NSTextField` is active first responder!
    private func installSingleKeyMonitor() {
        removeSingleKeyMonitor()
        keyMonitor = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { event in
            let flags = event.modifierFlags.intersection(.deviceIndependentFlagsMask)
            guard flags.subtracting([.shift, .capsLock]).isEmpty else { return event }
            guard !showQuickSwitcher, !showFullWeb, securityOverlay?.isBiometricLocked != true else { return event }
            if let responder = NSApp.keyWindow?.firstResponder,
               responder is NSTextView || responder is NSTextField {
                return event
            }
            guard let chars = event.charactersIgnoringModifiers?.lowercased() else { return event }
            if chars == "/" {
                searchFocused = true
                return nil
            }
            if chars == "e" && selectedMessages.contains(where: \.canArchive) {
                triggerArchiveShortcut()
                return nil
            }
            return event
        }
    }

    private func removeSingleKeyMonitor() {
        if let monitor = keyMonitor {
            NSEvent.removeMonitor(monitor)
            keyMonitor = nil
        }
    }

    private func triggerArchiveShortcut() {
        let archivable = selectedMessages.filter(\.canArchive)
        guard !archivable.isEmpty else { return }
        if archivable.count == 1, let single = archivable.first {
            confirmArchiveSingle = single
        } else {
            confirmArchiveBatch = true
        }
    }

    private func openComposeWindow(_ seed: MailDraftSeed) {
        let id = composeWindows.register(seed)
        openWindow(id: "compose", value: id)
    }

    private func triggerComposeReply(for mail: MailItem, mode: String) {
        let isForward = mode == "forward"
        Task {
            do {
                let path = mail.path + "/compose-context?mode=" + mailSegment(mode)
                let ctx = try await store.session.get(MailReply.self, path)
                guard ctx.accountId == mail.accountId else { return }
                let seed = MailDraftSeed(
                    account: ctx.accountId,
                    mode: ctx.mode ?? mode,
                    from: ctx.suggestedFrom?.address ?? "",
                    fromName: ctx.suggestedFrom?.displayName ?? "",
                    replyTo: ctx.suggestedFrom?.replyTo ?? "",
                    to: isForward ? "" : (ctx.to ?? []).map(\.formatted).joined(separator: ", "),
                    cc: isForward ? "" : (ctx.cc ?? []).map(\.formatted).joined(separator: ", "),
                    subject: ctx.subject,
                    body: ctx.textBody,
                    inReplyTo: isForward ? "" : (ctx.inReplyTo ?? ""),
                    references: isForward ? [] : (ctx.references ?? []),
                    replyToMessageId: isForward ? "" : (ctx.replyToMessageId ?? ""),
                    forwardSourceMessageId: isForward ? (ctx.forwardSourceMessageId ?? mail.id) : ""
                )
                openComposeWindow(seed)
            } catch {
                notice = error.localizedDescription
            }
        }
    }

    private func performFlag(_ item: MailItem, read: Bool? = nil, star: Bool? = nil) {
        Task {
            do { _ = try await store.setFlag(item, read: read, star: star) }
            catch { notice = error.localizedDescription }
        }
    }

    private func performToggleCollect(_ item: MailItem) {
        Task {
            do { _ = try await store.toggleCollect(item) }
            catch { notice = error.localizedDescription }
        }
    }

    private func performBatchFlags(isRead: Bool? = nil, isStarred: Bool? = nil) {
        let ids = selectedIDs
        Task {
            do {
                let res = try await store.batchSetFlags(ids: ids, isRead: isRead, isStarred: isStarred)
                if res.hasFailures {
                    notice = "已完成 \(res.succeededCount) 封，\(res.failedCount) 封失败。"
                }
            } catch { notice = error.localizedDescription }
        }
    }

    private func performBatchArchive() {
        let ids = selectedIDs
        Task {
            do {
                let res = try await store.batchArchive(ids: ids)
                selectedIDs.removeAll()
                if res.hasFailures {
                    notice = "已归档 \(res.succeededCount) 封，\(res.failedCount) 封失败。"
                }
            } catch { notice = error.localizedDescription }
        }
    }

    private func triggerSync(_ account: MailNavigation.Account) {
        isSyncing = true
        Task {
            defer { isSyncing = false }
            do {
                try await store.syncAccount(id: account.id)
                notice = "已为「\(account.label)」排队同步任务。"
            } catch { notice = error.localizedDescription }
        }
    }
}

/// `⌘K` Quick Switcher command palette for macOS.
@MainActor
private struct MacQuickSwitcherSheet: View {
    let store: MailStore
    @Environment(\.dismiss) private var dismiss
    @State private var query = ""
    @FocusState private var queryFocused: Bool

    private struct Target: Identifiable {
        let id: String
        let title: String
        let subtitle: String
        let icon: String
        let apply: @MainActor () -> Void
    }

    private var targets: [Target] {
        var list: [Target] = [
            Target(id: "box-inbox", title: "收件箱", subtitle: "系统箱", icon: "tray") {
                var f = store.filter; f.box = .inbox; store.selectFilter(f)
            },
            Target(id: "box-starred", title: "星标", subtitle: "系统箱", icon: "star") {
                var f = store.filter; f.box = .starred; store.selectFilter(f)
            },
            Target(id: "box-drafts", title: "草稿箱", subtitle: "系统箱", icon: "doc.text") {
                var f = store.filter; f.box = .drafts; f.unreadOnly = false; f.attachmentsOnly = false; store.selectFilter(f)
            },
            Target(id: "box-sent", title: "已发送", subtitle: "系统箱", icon: "paperplane") {
                var f = store.filter; f.box = .sent; f.unreadOnly = false; store.selectFilter(f)
            },
            Target(id: "box-all", title: "全部邮件", subtitle: "系统箱", icon: "tray.full") {
                var f = store.filter; f.box = .all; store.selectFilter(f)
            },
            Target(id: "acc-all", title: "全部邮箱", subtitle: "账号范围", icon: "tray.2.fill") {
                var f = store.filter; f.account = ""; store.selectFilter(f)
            }
        ]
        for acc in store.nav?.accounts ?? [] {
            list.append(Target(id: "acc-\(acc.id)", title: acc.label, subtitle: acc.email, icon: "envelope") {
                var f = store.filter; f.account = acc.id; store.selectFilter(f)
            })
        }
        for folder in store.nav?.folders ?? [] {
            list.append(Target(id: "fld-\(folder.id)", title: folder.path, subtitle: "归档文件夹", icon: "folder") {
                var f = store.filter; f.box = .folder(folder.path); store.selectFilter(f)
            })
        }
        let q = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !q.isEmpty else { return list }
        return list.filter { $0.title.lowercased().contains(q) || $0.subtitle.lowercased().contains(q) }
    }

    var body: some View {
        VStack(spacing: 0) {
            HStack(spacing: DesignTokens.Spacing.sm) {
                Image(systemName: "magnifyingglass")
                    .foregroundStyle(DesignTokens.textSecondary)
                TextField("输入箱名、账号或文件夹快速切换…", text: $query)
                    .textFieldStyle(.plain)
                    .font(.body)
                    .focused($queryFocused)
                    .onSubmit {
                        if let first = targets.first {
                            first.apply()
                            dismiss()
                        }
                    }
                Button("Esc") { dismiss() }
                    .font(.caption.monospaced())
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                    .keyboardShortcut(.escape, modifiers: [])
            }
            .padding(DesignTokens.Spacing.md)
            .background(DesignTokens.bgSurface)

            Divider()

            List(targets) { item in
                Button {
                    item.apply()
                    dismiss()
                } label: {
                    HStack(spacing: DesignTokens.Spacing.md) {
                        Image(systemName: item.icon)
                            .foregroundStyle(DesignTokens.brand)
                            .frame(width: 20)
                        VStack(alignment: .leading, spacing: 1) {
                            Text(item.title)
                                .font(.subheadline.weight(.medium))
                                .foregroundStyle(DesignTokens.textPrimary)
                            Text(item.subtitle)
                                .font(.caption)
                                .foregroundStyle(DesignTokens.textSecondary)
                        }
                        Spacer()
                    }
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
            }
            .listStyle(.plain)
        }
        .frame(width: 460, height: 360)
        .background(DesignTokens.bgCanvas)
        .onAppear { queryFocused = true }
    }
}
