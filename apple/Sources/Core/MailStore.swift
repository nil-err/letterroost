import Foundation

public struct BatchOperationSummary: Equatable, Sendable {
    public let succeededCount: Int
    public let failedCount: Int
    public let firstError: String?

    public var hasFailures: Bool { failedCount > 0 }
}

/// Primary mailbox, list, pagination, cache-first, and optimistic mutation store.
/// - P1-10 fix: Every optimistic mutation captures `(loadGeneration, filter, scope)` and performs
///   surgical per-ID rollback/cache write ONLY if the store is still on the exact same view & generation.
/// - P1-11 fix: Re-checks `session.isCurrentScope` before EVERY cache write AND contact ingest.
@MainActor
@Observable
public final class MailStore {
    public let session: SessionCoordinator

    public var filter = MailFilter()
    public private(set) var previousNonStarredBox: MailBox = .inbox
    public private(set) var nav: MailNavigation?
    public private(set) var rows: [MailItem] = []
    public private(set) var drafts: [MailDraftSummary] = []
    public private(set) var total = 0
    public private(set) var isRefreshing = false
    public private(set) var isLoadingMore = false
    public private(set) var isSwitchingWithoutCache = false
    public private(set) var hasLoadedOnce = false
    public private(set) var refreshBannerError: String?
    public private(set) var loadMoreError: String?
    public private(set) var lastRefreshedAt: Date?
    public private(set) var pendingMessageIDs = Set<String>()

    private var loadGeneration: UInt64 = 0
    private var offset = 0
    private var loadedFilter: MailFilter?
    private var activeLoadTask: Task<Void, Never>?

    public init(session: SessionCoordinator) {
        self.session = session
        session.onSessionReset = { [weak self] in
            self?.resetInMemoryState()
        }
    }

    public var account: MailNavigation.Account? {
        nav?.accounts.first { $0.id == filter.account }
    }

    public var errorAccounts: [MailNavigation.Account] {
        (nav?.accounts ?? []).filter(\.hasSyncError)
    }

    public var canLoadMore: Bool {
        filter.box != .drafts && loadedFilter == filter && offset < total
    }

    public var isCurrentListEmpty: Bool {
        filter.box == .drafts ? drafts.isEmpty : rows.isEmpty
    }

    private func isSameView(gen: UInt64, filter capturedFilter: MailFilter, scope: SessionScope) -> Bool {
        gen == loadGeneration &&
        capturedFilter == self.filter &&
        loadedFilter == capturedFilter &&
        session.isCurrentScope(scope)
    }

    public func resetInMemoryState() {
        loadGeneration &+= 1
        activeLoadTask?.cancel()
        activeLoadTask = nil
        nav = nil
        rows = []
        drafts = []
        total = 0
        offset = 0
        loadedFilter = nil
        filter = MailFilter()
        previousNonStarredBox = .inbox
        isRefreshing = false
        isLoadingMore = false
        isSwitchingWithoutCache = false
        hasLoadedOnce = false
        refreshBannerError = nil
        loadMoreError = nil
        lastRefreshedAt = nil
        pendingMessageIDs = []
    }

    // MARK: - Cold-Start Cache-First Bootstrap

    public func bootstrap() async {
        guard let scope = session.currentScope else { return }
        async let cachedNav = session.cacheStore.loadNavigation(scope: scope)
        async let cachedBucket = session.cacheStore.loadBucket(filter: filter, scope: scope, now: session.clock())
        await session.contactIndex.load(scope: scope)

        let (loadedNav, loadedBucket) = await (cachedNav, cachedBucket)
        guard session.isCurrentScope(scope) else { return }

        if let loadedNav {
            nav = loadedNav
        }
        if let loadedBucket {
            rows = loadedBucket.rows
            total = loadedBucket.total
            offset = loadedBucket.rows.count
            loadedFilter = filter
            hasLoadedOnce = true
        }
        await refresh(debounce: false)
    }

    // MARK: - Filter Switching (Zero Blank Flash)

    public func selectFilter(_ next: MailFilter, debounce: Bool = false) {
        if next.box != .starred && next.box != .drafts {
            previousNonStarredBox = next.box
        }
        filter = next
        scheduleLoad(debounce: debounce)
    }

    public func resetQuickFilters() {
        var next = filter
        next.unreadOnly = false
        next.attachmentsOnly = false
        if next.box == .starred {
            next.box = previousNonStarredBox
        }
        selectFilter(next)
    }

    public func toggleUnreadQuickFilter() {
        var next = filter
        next.unreadOnly.toggle()
        selectFilter(next)
    }

    public func toggleStarredQuickFilter() {
        var next = filter
        if next.box == .starred {
            next.box = previousNonStarredBox
        } else {
            if next.box != .drafts {
                previousNonStarredBox = next.box
            }
            next.box = .starred
        }
        selectFilter(next)
    }

    public func toggleAttachmentsQuickFilter() {
        var next = filter
        next.attachmentsOnly.toggle()
        selectFilter(next)
    }

    public func scheduleLoad(debounce: Bool = false) {
        activeLoadTask?.cancel()
        activeLoadTask = Task { [weak self] in
            await self?.refresh(debounce: debounce)
        }
    }

    public func refreshOnForegroundIfStale() async {
        guard session.isAuthenticated else { return }
        await session.refreshTokenIfNeeded()
        guard !isRefreshing else { return }
        if let last = lastRefreshedAt, session.clock().timeIntervalSince(last) < 15 {
            return
        }
        await refresh(debounce: false)
    }

    // MARK: - Core Fetch with Generation & SessionScope Isolation

    public func refresh(debounce: Bool = false) async {
        guard let scope = session.currentScope else { return }
        loadGeneration &+= 1
        let gen = loadGeneration
        let requested = filter

        isLoadingMore = false
        loadMoreError = nil
        refreshBannerError = nil

        // Cache-first swap when changing filter; NEVER clear `rows = []` on cache miss!
        if loadedFilter != requested {
            if requested.isCacheable,
               let cached = await session.cacheStore.loadBucket(filter: requested, scope: scope, now: session.clock()),
               gen == loadGeneration,
               session.isCurrentScope(scope) {
                rows = cached.rows
                drafts = []
                total = cached.total
                offset = cached.rows.count
                loadedFilter = requested
                isSwitchingWithoutCache = false
                hasLoadedOnce = true
            } else if gen == loadGeneration {
                isSwitchingWithoutCache = !rows.isEmpty || !drafts.isEmpty
            }
        }

        isRefreshing = true
        defer {
            if gen == loadGeneration {
                isRefreshing = false
                isSwitchingWithoutCache = false
            }
        }

        do {
            if debounce && !requested.search.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                try await Task.sleep(for: .milliseconds(280))
            }
            guard gen == loadGeneration, session.isCurrentScope(scope), !Task.isCancelled else { return }

            if nav == nil || !debounce || requested.search.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                let (tree, navScope) = try await session.getWithScope(MailNavigation.self, "/api/nav/tree", expectedScope: scope)
                guard gen == loadGeneration, session.isCurrentScope(navScope), !Task.isCancelled else { return }
                nav = tree
                await session.cacheStore.saveNavigation(tree, scope: navScope, now: session.clock())
                guard gen == loadGeneration, session.isCurrentScope(navScope), !Task.isCancelled else { return }

                if !requested.account.isEmpty && !tree.accounts.contains(where: { $0.id == requested.account }) {
                    filter = MailFilter()
                    scheduleLoad(debounce: false)
                    return
                }
                if case .folder(let path) = requested.box, !tree.folders.contains(where: { $0.path == path }) {
                    filter = MailFilter(account: requested.account)
                    scheduleLoad(debounce: false)
                    return
                }
            }

            if requested.box == .drafts {
                let path = requested.account.isEmpty
                    ? "/api/drafts"
                    : "/api/drafts?account_id=" + mailSegment(requested.account)
                let (res, draftScope) = try await session.getWithScope(MailDraftListResponse.self, path, expectedScope: scope)
                guard gen == loadGeneration, requested == filter, session.isCurrentScope(draftScope), !Task.isCancelled else {
                    return
                }
                let q = requested.search.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
                let filtered = q.isEmpty ? res.drafts : res.drafts.filter {
                    $0.subject.lowercased().contains(q) ||
                    $0.textBody.lowercased().contains(q) ||
                    $0.recipientSummary.lowercased().contains(q) ||
                    $0.accountEmail.lowercased().contains(q)
                }
                rows = []
                drafts = filtered
                total = filtered.count
                offset = filtered.count
                loadedFilter = requested
                hasLoadedOnce = true
                lastRefreshedAt = session.clock()
                return
            }

            let (page, pageScope) = try await session.getWithScope(MailPage.self, requested.path(offset: 0), expectedScope: scope)
            // Red-Team C1 critical gate: never write late success response into memory or disk after session/filter change.
            guard gen == loadGeneration, requested == filter, session.isCurrentScope(pageScope), !Task.isCancelled else {
                return
            }

            var seen = Set<String>()
            let deduped = page.items.filter { seen.insert($0.id).inserted }
            drafts = []
            rows = deduped
            total = page.total
            offset = deduped.isEmpty ? page.total : deduped.count
            loadedFilter = requested
            hasLoadedOnce = true
            lastRefreshedAt = session.clock()

            if requested.isCacheable {
                guard session.isCurrentScope(pageScope), !Task.isCancelled else { return }
                let workIDs = nav?.workAccountIDs ?? []
                await session.cacheStore.saveBucket(
                    filter: requested,
                    rows: deduped,
                    total: page.total,
                    workAccountIDs: workIDs,
                    scope: pageScope,
                    now: session.clock()
                )
            }
            // P1-11 gate: re-verify scope AFTER awaiting disk cache write before ingesting contacts!
            guard gen == loadGeneration, session.isCurrentScope(pageScope), !Task.isCancelled else { return }
            await session.contactIndex.ingest(messages: deduped, scope: pageScope, now: session.clock())
        } catch let apiError as APIError where apiError == .cancelled {
            return
        } catch is CancellationError {
            return
        } catch {
            guard gen == loadGeneration, session.isCurrentScope(scope) else { return }
            refreshBannerError = error.localizedDescription
        }
    }

    // MARK: - Automatic Infinite Pagination

    public func loadMoreIfNeeded(currentItemID: String) {
        guard canLoadMore, !isLoadingMore, !isRefreshing else { return }
        guard let idx = rows.firstIndex(where: { $0.id == currentItemID }) else { return }
        let threshold = max(0, rows.count - 5)
        guard idx >= threshold else { return }
        Task { [weak self] in
            await self?.loadMore()
        }
    }

    public func loadMore() async {
        guard canLoadMore, !isLoadingMore, !isRefreshing, let scope = session.currentScope else { return }
        let gen = loadGeneration
        let requested = filter
        let start = offset

        isLoadingMore = true
        loadMoreError = nil
        defer {
            if gen == loadGeneration {
                isLoadingMore = false
            }
        }

        do {
            let (page, pageScope) = try await session.getWithScope(MailPage.self, requested.path(offset: start), expectedScope: scope)
            guard gen == loadGeneration, requested == filter, session.isCurrentScope(pageScope), !Task.isCancelled else {
                return
            }
            var seen = Set(rows.map(\.id))
            let appended = page.items.filter { seen.insert($0.id).inserted }
            rows.append(contentsOf: appended)
            total = page.total
            offset = page.items.isEmpty ? page.total : start + page.items.count
            guard session.isCurrentScope(pageScope), !Task.isCancelled else { return }
            await session.contactIndex.ingest(messages: appended, scope: pageScope, now: session.clock())
        } catch let apiError as APIError where apiError == .cancelled {
            return
        } catch is CancellationError {
            return
        } catch {
            guard gen == loadGeneration, session.isCurrentScope(scope) else { return }
            loadMoreError = error.localizedDescription
        }
    }

    // MARK: - Optimistic Mutations with Generation-Bound Surgical Rollback (P1-10)

    /// Silent optimistic mark-read used when opening an unread email in the reader (zero modal spinner).
    /// Keeps the row visible in `unreadOnly` view until next refresh so navigating back doesn't jump.
    public func markReadSilently(id: String) async {
        guard let scope = session.currentScope else { return }
        guard let idx = rows.firstIndex(where: { $0.id == id }) else {
            _ = try? await session.writeJSON(
                "/api/messages/" + mailSegment(id) + "/flags",
                ["is_read": true],
                expectedScope: scope
            )
            return
        }
        guard !rows[idx].isRead else { return }

        let capturedGen = loadGeneration
        let capturedFilter = filter
        let item = rows[idx]
        rows[idx].isRead = true
        adjustUnreadCount(accountID: item.accountId, delta: -1)

        do {
            _ = try await session.writeJSON(item.path + "/flags", ["is_read": true], expectedScope: scope)
            guard session.isCurrentScope(scope) else { return }
            if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope) {
                await persistCurrentBucketSnapshot(scope: scope, expectedGen: capturedGen, expectedFilter: capturedFilter)
            }
            await refreshNavigationSilently(scope: scope)
        } catch {
            guard session.isCurrentScope(scope) else { return }
            // P1-10: Surgical rollback ONLY for this item if still on same view/generation.
            if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope),
               let currentIdx = rows.firstIndex(where: { $0.id == id }) {
                rows[currentIdx].isRead = false
            }
            adjustUnreadCount(accountID: item.accountId, delta: 1)
            refreshBannerError = "自动标记已读失败：\(error.localizedDescription)"
        }
    }

    public func setFlag(_ item: MailItem, read: Bool? = nil, star: Bool? = nil) async throws -> MailItem {
        guard let scope = session.currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        guard pendingMessageIDs.insert(item.id).inserted else { return item }
        defer { pendingMessageIDs.remove(item.id) }

        let capturedGen = loadGeneration
        let capturedFilter = filter
        let originalRow = rows.first(where: { $0.id == item.id })

        var updated = item
        if let read { updated.isRead = read }
        if let star { updated.isStarred = star }

        var unreadDelta = 0
        var removedFromView = false
        if let idx = rows.firstIndex(where: { $0.id == item.id }) {
            let wasRead = rows[idx].isRead
            if let read, read != wasRead {
                unreadDelta = read ? -1 : 1
                adjustUnreadCount(accountID: item.accountId, delta: unreadDelta)
            }
            let removeForStar = (capturedFilter.box == .starred && star == false)
            let removeForUnread = (capturedFilter.unreadOnly && read == true)
            if removeForStar || removeForUnread {
                rows.remove(at: idx)
                total = max(0, total - 1)
                offset = max(0, offset - 1)
                removedFromView = true
            } else {
                rows[idx].isRead = updated.isRead
                rows[idx].isStarred = updated.isStarred
            }
        }

        do {
            var fields: [String: Any] = [:]
            if let read { fields["is_read"] = read }
            if let star { fields["is_starred"] = star }
            _ = try await session.writeJSON(item.path + "/flags", fields, expectedScope: scope)
            guard session.isCurrentScope(scope) else { return updated }
            if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope) {
                await persistCurrentBucketSnapshot(scope: scope, expectedGen: capturedGen, expectedFilter: capturedFilter)
            }
            await refreshNavigationSilently(scope: scope)
            return updated
        } catch {
            if session.isCurrentScope(scope) {
                if unreadDelta != 0 {
                    adjustUnreadCount(accountID: item.accountId, delta: -unreadDelta)
                }
                // P1-10: NEVER overwrite a newly switched view; surgically roll back ONLY on the same view/gen.
                if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope), let originalRow {
                    if removedFromView {
                        restoreSingleRow(originalRow)
                    } else if let idx = rows.firstIndex(where: { $0.id == originalRow.id }) {
                        rows[idx].isRead = originalRow.isRead
                        rows[idx].isStarred = originalRow.isStarred
                    }
                }
            }
            throw error
        }
    }

    public func toggleCollect(_ item: MailItem) async throws -> MailItem {
        guard let scope = session.currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        guard pendingMessageIDs.insert(item.id).inserted else { return item }
        defer { pendingMessageIDs.remove(item.id) }

        let capturedGen = loadGeneration
        let capturedFilter = filter
        let originalRow = rows.first(where: { $0.id == item.id })

        var updated = item
        let existingCollect = item.folders?.first(where: { $0.path == "Collect" })
        var removedFromView = false

        if let existingCollect {
            updated.folders = (updated.folders ?? []).filter { $0.id != existingCollect.id }
            if let idx = rows.firstIndex(where: { $0.id == item.id }) {
                if case .folder(let path) = capturedFilter.box, path == "Collect" {
                    rows.remove(at: idx)
                    total = max(0, total - 1)
                    offset = max(0, offset - 1)
                    removedFromView = true
                } else {
                    rows[idx].folders = updated.folders
                }
            }
            do {
                _ = try await session.request(
                    item.path + "/folders/" + mailSegment(existingCollect.id),
                    method: "DELETE",
                    expectedScope: scope
                )
                guard session.isCurrentScope(scope) else { return updated }
                if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope) {
                    await persistCurrentBucketSnapshot(scope: scope, expectedGen: capturedGen, expectedFilter: capturedFilter)
                }
                await refreshNavigationSilently(scope: scope)
                return updated
            } catch {
                if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope), let originalRow {
                    if removedFromView {
                        restoreSingleRow(originalRow)
                    } else if let idx = rows.firstIndex(where: { $0.id == originalRow.id }) {
                        rows[idx].folders = originalRow.folders
                    }
                }
                throw error
            }
        } else {
            let placeholder = MailItem.FolderRef(id: "collect-optimistic", path: "Collect", kind: "collection")
            updated.folders = (updated.folders ?? []) + [placeholder]
            if let idx = rows.firstIndex(where: { $0.id == item.id }) {
                rows[idx].folders = updated.folders
            }
            do {
                _ = try await session.writeJSON(item.path + "/folders", ["folder_path": "Collect"], expectedScope: scope)
                guard session.isCurrentScope(scope) else { return updated }
                if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope) {
                    await persistCurrentBucketSnapshot(scope: scope, expectedGen: capturedGen, expectedFilter: capturedFilter)
                }
                await refreshNavigationSilently(scope: scope)
                return updated
            } catch {
                if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope),
                   let originalRow,
                   let idx = rows.firstIndex(where: { $0.id == originalRow.id }) {
                    rows[idx].folders = originalRow.folders
                }
                throw error
            }
        }
    }

    public func archive(_ item: MailItem) async throws {
        guard let scope = session.currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        let capturedGen = loadGeneration
        let capturedFilter = filter
        let originalRow = rows.first(where: { $0.id == item.id })

        var unreadDelta = 0
        var removedFromView = false
        if let idx = rows.firstIndex(where: { $0.id == item.id }) {
            if !rows[idx].isRead && capturedFilter.box == .inbox {
                unreadDelta = -1
                adjustUnreadCount(accountID: item.accountId, delta: unreadDelta)
            }
            if capturedFilter.box == .inbox {
                rows.remove(at: idx)
                total = max(0, total - 1)
                offset = max(0, offset - 1)
                removedFromView = true
            } else {
                rows[idx].state = "ARCHIVE_REQUESTED"
                rows[idx].inboxActive = false
            }
        }

        do {
            _ = try await session.writeJSON(
                item.path + "/archive",
                ["copy_to_folder_path": "", "note": ""],
                expectedScope: scope
            )
            guard session.isCurrentScope(scope) else { return }
            if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope) {
                await persistCurrentBucketSnapshot(scope: scope, expectedGen: capturedGen, expectedFilter: capturedFilter)
            }
            await refreshNavigationSilently(scope: scope)
        } catch {
            if session.isCurrentScope(scope) {
                if unreadDelta != 0 {
                    adjustUnreadCount(accountID: item.accountId, delta: -unreadDelta)
                }
                if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope), let originalRow {
                    if removedFromView {
                        restoreSingleRow(originalRow)
                    } else if let idx = rows.firstIndex(where: { $0.id == originalRow.id }) {
                        rows[idx].state = originalRow.state
                        rows[idx].inboxActive = originalRow.inboxActive
                    }
                }
            }
            throw error
        }
    }

    public func batchSetFlags(ids: Set<String>, isRead: Bool? = nil, isStarred: Bool? = nil) async throws -> BatchOperationSummary {
        guard !ids.isEmpty, isRead != nil || isStarred != nil else {
            return BatchOperationSummary(succeededCount: 0, failedCount: 0, firstError: nil)
        }
        guard let scope = session.currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }

        let capturedGen = loadGeneration
        let capturedFilter = filter
        let targetIDs = Array(ids)
        let snapshots = Dictionary(uniqueKeysWithValues: rows.filter { ids.contains($0.id) }.map { ($0.id, $0) })

        var updatedRows: [MailItem] = []
        updatedRows.reserveCapacity(rows.count)
        for var row in rows {
            if ids.contains(row.id) {
                if let isRead, isRead != row.isRead {
                    adjustUnreadCount(accountID: row.accountId, delta: isRead ? -1 : 1)
                    row.isRead = isRead
                }
                if let isStarred {
                    row.isStarred = isStarred
                }
                let removeStar = capturedFilter.box == .starred && isStarred == false
                let removeUnread = capturedFilter.unreadOnly && isRead == true
                if removeStar || removeUnread {
                    continue
                }
            }
            updatedRows.append(row)
        }
        let removedCount = rows.count - updatedRows.count
        rows = updatedRows
        total = max(0, total - removedCount)
        offset = max(0, offset - removedCount)

        var payload: [String: Any] = ["message_ids": targetIDs]
        if let isRead { payload["is_read"] = isRead }
        if let isStarred { payload["is_starred"] = isStarred }

        do {
            let data = try await session.writeJSON("/api/messages/batch-flags", payload, expectedScope: scope)
            guard session.isCurrentScope(scope) else {
                return BatchOperationSummary(succeededCount: 0, failedCount: 0, firstError: nil)
            }
            let res = try SessionCoordinator.makeDecoder().decode(BatchFlagsResponse.self, from: data)
            if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope) {
                if !res.failed.isEmpty {
                    rollbackSpecificRows(failedIDs: Set(res.failed.map(\.id)), snapshots: snapshots)
                }
                await persistCurrentBucketSnapshot(scope: scope, expectedGen: capturedGen, expectedFilter: capturedFilter)
            }
            await refreshNavigationSilently(scope: scope)
            return BatchOperationSummary(
                succeededCount: res.updated.count,
                failedCount: res.failed.count,
                firstError: res.failed.first?.error
            )
        } catch {
            if session.isCurrentScope(scope) {
                if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope) {
                    rollbackSpecificRows(failedIDs: ids, snapshots: snapshots)
                }
                await refreshNavigationSilently(scope: scope)
            }
            throw error
        }
    }

    public func batchArchive(ids: Set<String>) async throws -> BatchOperationSummary {
        let archivableIDs = rows.filter { ids.contains($0.id) && $0.canArchive }.map(\.id)
        guard !archivableIDs.isEmpty else {
            return BatchOperationSummary(succeededCount: 0, failedCount: 0, firstError: nil)
        }
        guard let scope = session.currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }

        let capturedGen = loadGeneration
        let capturedFilter = filter
        let targetSet = Set(archivableIDs)
        let snapshots = Dictionary(uniqueKeysWithValues: rows.filter { targetSet.contains($0.id) }.map { ($0.id, $0) })

        var updatedRows: [MailItem] = []
        updatedRows.reserveCapacity(rows.count)
        for var row in rows {
            if targetSet.contains(row.id) {
                if !row.isRead && capturedFilter.box == .inbox {
                    adjustUnreadCount(accountID: row.accountId, delta: -1)
                }
                if capturedFilter.box == .inbox {
                    continue
                }
                row.state = "ARCHIVE_REQUESTED"
                row.inboxActive = false
            }
            updatedRows.append(row)
        }
        let removedCount = rows.count - updatedRows.count
        rows = updatedRows
        total = max(0, total - removedCount)
        offset = max(0, offset - removedCount)

        do {
            let data = try await session.writeJSON(
                "/api/messages/batch-archive",
                ["message_ids": archivableIDs, "copy_to_folder_path": "", "note": ""],
                expectedScope: scope
            )
            guard session.isCurrentScope(scope) else {
                return BatchOperationSummary(succeededCount: 0, failedCount: 0, firstError: nil)
            }
            let res = try SessionCoordinator.makeDecoder().decode(BatchArchiveResponse.self, from: data)
            if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope) {
                if !res.failed.isEmpty {
                    rollbackSpecificRows(failedIDs: Set(res.failed.map(\.id)), snapshots: snapshots)
                }
                await persistCurrentBucketSnapshot(scope: scope, expectedGen: capturedGen, expectedFilter: capturedFilter)
            }
            await refreshNavigationSilently(scope: scope)
            return BatchOperationSummary(
                succeededCount: res.archived.count,
                failedCount: res.failed.count,
                firstError: res.failed.first?.error
            )
        } catch {
            if session.isCurrentScope(scope) {
                if isSameView(gen: capturedGen, filter: capturedFilter, scope: scope) {
                    rollbackSpecificRows(failedIDs: targetSet, snapshots: snapshots)
                }
                await refreshNavigationSilently(scope: scope)
            }
            throw error
        }
    }

    public func deleteDraft(_ draft: MailDraftSummary) async throws {
        guard let scope = session.currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        _ = try await session.request("/api/drafts/" + mailSegment(draft.id), method: "DELETE", expectedScope: scope)
        guard session.isCurrentScope(scope) else { return }
        drafts.removeAll { $0.id == draft.id }
        if filter.box == .drafts {
            total = drafts.count
        }
        await refreshNavigationSilently(scope: scope)
    }

    public func createFolder(path: String) async throws {
        guard let scope = session.currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        _ = try await session.writeJSON(
            "/api/folders",
            ["path": path.trimmingCharacters(in: .whitespacesAndNewlines)],
            expectedScope: scope
        )
        guard session.isCurrentScope(scope) else { return }
        await refresh(debounce: false)
    }

    public func renameFolder(id: String, oldPath: String, newPath: String) async throws {
        guard let scope = session.currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        _ = try await session.writeJSON(
            "/api/folders/" + mailSegment(id),
            ["path": newPath.trimmingCharacters(in: .whitespacesAndNewlines)],
            method: "PATCH",
            expectedScope: scope
        )
        guard session.isCurrentScope(scope) else { return }
        if case .folder(let selected) = filter.box,
           selected == oldPath || selected.hasPrefix(oldPath + "/") {
            filter.box = .inbox
        }
        await refresh(debounce: false)
    }

    public func deleteFolder(id: String, path: String) async throws {
        guard let scope = session.currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        _ = try await session.request("/api/folders/" + mailSegment(id), method: "DELETE", expectedScope: scope)
        guard session.isCurrentScope(scope) else { return }
        if case .folder(let selected) = filter.box,
           selected == path || selected.hasPrefix(path + "/") {
            filter.box = .inbox
        }
        await refresh(debounce: false)
    }

    public func syncAccount(id: String) async throws {
        guard let scope = session.currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        _ = try await session.writeJSON("/api/accounts/" + mailSegment(id) + "/sync", [:], expectedScope: scope)
    }

    // MARK: - Helpers

    private func restoreSingleRow(_ original: MailItem) {
        if let idx = rows.firstIndex(where: { $0.id == original.id }) {
            rows[idx] = original
        } else {
            rows.insert(original, at: 0)
            total += 1
            offset += 1
            rows.sort { ($0.date ?? .distantPast) > ($1.date ?? .distantPast) }
        }
    }

    private func rollbackSpecificRows(failedIDs: Set<String>, snapshots: [String: MailItem]) {
        for id in failedIDs {
            guard let original = snapshots[id] else { continue }
            if let idx = rows.firstIndex(where: { $0.id == id }) {
                rows[idx] = original
            } else {
                rows.insert(original, at: 0)
                total += 1
                offset += 1
            }
        }
        rows.sort { ($0.date ?? .distantPast) > ($1.date ?? .distantPast) }
    }

    private func adjustUnreadCount(accountID: String, delta: Int) {
        guard var currentNav = nav else { return }
        if let inboxUnread = currentNav.unified["inbox_unread"] {
            currentNav.unified["inbox_unread"] = max(0, inboxUnread + delta)
        }
        if let idx = currentNav.accounts.firstIndex(where: { $0.id == accountID }) {
            let acc = currentNav.accounts[idx]
            currentNav.accounts[idx] = MailNavigation.Account(
                id: acc.id,
                name: acc.name,
                email: acc.email,
                providerType: acc.providerType,
                unreadCount: max(0, acc.unreadCount + delta),
                inboxCount: acc.inboxCount,
                sentCount: acc.sentCount,
                totalCount: acc.totalCount,
                sensitivity: acc.sensitivity,
                syncStatus: acc.syncStatus,
                lastError: acc.lastError
            )
        }
        nav = currentNav
    }

    private func persistCurrentBucketSnapshot(scope: SessionScope, expectedGen: UInt64, expectedFilter: MailFilter) async {
        guard expectedFilter.isCacheable,
              isSameView(gen: expectedGen, filter: expectedFilter, scope: scope) else {
            return
        }
        let workIDs = nav?.workAccountIDs ?? []
        await session.cacheStore.saveBucket(
            filter: expectedFilter,
            rows: rows,
            total: total,
            workAccountIDs: workIDs,
            scope: scope,
            now: session.clock()
        )
    }

    private func refreshNavigationSilently(scope: SessionScope) async {
        guard let (tree, navScope) = try? await session.getWithScope(MailNavigation.self, "/api/nav/tree", expectedScope: scope),
              session.isCurrentScope(navScope), navScope == scope else {
            return
        }
        nav = tree
        await session.cacheStore.saveNavigation(tree, scope: navScope, now: session.clock())
    }
}
