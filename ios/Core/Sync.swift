import Foundation

// Exactly one owner per grant/account in the app. Awaiting HTTP never exposes a partial page.
@MainActor
final class MailSync {
    let client: Client
    private let file: CacheFile
    private let save: (Cache) throws -> Void
    private var state: Cache
    private(set) var cleanupPending = false
    private var checking = false
    private(set) var needsVerification: Bool {
        get { checking || (state.expires.map { $0 <= Date() } ?? false) }
        set { checking = newValue }
    }
    private(set) var requiresAuthorization = false
    private enum AccessError: Error { case denied }
    private(set) var busy = false
    private var api = ""
    private enum WriteError: Error { case forbidden }

    init(root: URL, client: Client, save: ((Cache) throws -> Void)? = nil) throws {
        self.client = client
        let storage = try CacheFile(root: root, client: client)
        file = storage
        self.save = save ?? storage.save
        switch try storage.accessState() {
        case .denied(let count):
            // Do not even decode the old checkpoint while deletion is pending.
            state = Cache(deniedCount: count)
            cleanupPending = true
        case .scrubbed(let count):
            state = Cache(deniedCount: count)
        case .reauthorize:
            state = try storage.load()
            needsVerification = true
            requiresAuthorization = true
        case .checking:
            state = try storage.load()
            needsVerification = state.deniedCount == nil
        case .allowed:
            state = try storage.load()
        }
        do { try maintain() }
        catch { if !cleanupPending { throw error } }
    }

    var cache: Cache {
        if needsVerification { return Cache() }
        return state
    }

    private func commit(_ next: Cache) throws {
        guard !needsVerification, state.deniedCount == nil else {
            throw SyncError.locked
        }
        var checkpoint = next
        // Editor changes can arrive while a network page is in flight.
        checkpoint.drafts = state.drafts
        try save(checkpoint)
        state = checkpoint
    }

    func saveDrafts(_ drafts: [Draft]) throws {
        guard !needsVerification, cache.deniedCount == nil else { throw SyncError.locked }
        var next = state
        next.drafts = drafts
        try save(next)
        state = next
    }

    func revoke() throws {
        let count = state.deniedCount ?? state.pending.count
        state = Cache(deniedCount: count)
        needsVerification = false
        requiresAuthorization = false
        cleanupPending = true
        // If the marker itself fails, still attempt the scrub. The preflight
        // checking record prevents offline disclosure if both writes fail.
        try? file.record(.denied(count))
        try save(state)
        try file.record(.scrubbed(count))
        cleanupPending = false
    }

    func maintain() throws {
        if cleanupPending { return try revoke() }
        if state.deniedCount != nil { return }
        if let expiry = state.expires, expiry <= Date() {
            if !checking {
                needsVerification = true
                try file.record(.checking)
            }
            return
        }
        if !busy && !needsVerification {
            var next = state
            try next.trim(now: Date())
            if next.letters.count != state.letters.count { try commit(next) }
        }
    }

    func configure(days: Int, capacity: Int = 500) throws {
        guard !busy else { throw SyncError.busy }
        guard (1...365).contains(days), (1...5000).contains(capacity) else { throw SyncError.invalid }
        var next = state
        if days > next.days || capacity > next.capacity { next.cursor = nil }
        next.days = days
        next.capacity = capacity
        try next.trim(now: Date())
        try commit(next)
    }

    func pin(_ id: String, enabled: Bool) throws {
        guard !busy, state.letters[id] != nil else { throw SyncError.busy }
        var next = state
        if enabled { next.pins.insert(id) } else { next.pins.remove(id) }
        try next.trim(now: Date())
        try commit(next)
    }

    func clearCache() throws {
        guard !busy else { throw SyncError.busy }
        var next = state
        next.resetIndex()
        next.pins.removeAll()
        try commit(next)
    }

    func enqueue(_ id: String, _ flag: Flag, target: Bool) throws {
        guard !busy else { throw SyncError.busy }
        guard state.writable, let mail = state.letters[id] else { throw SyncError.locked }
        var next = state
        next.pending.append(Mutation(id: id, flag: flag, target: target, version: mail.version))
        try commit(next)
    }

    func logoutPilot() async throws {
        guard !busy, client.isPilot else { throw SyncError.locked }
        busy = true
        defer { busy = false }
        // Explicit user intent is authoritative even if the network is down.
        let cleanup = Result { try revoke() }
        try await client.revokePilot()
        try cleanup.get()
    }

    func synchronize(onLock: () -> Void = {}) async throws {
        guard !busy else { throw SyncError.busy }
        try maintain()
        guard state.deniedCount == nil, !requiresAuthorization else { throw SyncError.locked }
        // Arm before any request that could report revocation. A crash here
        // requires online verification, never destructive cleanup on suspicion.
        try file.record(.checking)
        busy = true
        defer {
            busy = false
            if !needsVerification && state.deniedCount == nil { try? file.record(.allowed) }
        }
        let discovery: Discovery
        do { discovery = try await client.discover() }
        catch SyncError.http(401), SyncError.http(403) {
            // Anonymous discovery cannot establish which grant was denied.
            needsVerification = true
            throw SyncError.locked
        }
        api = discovery.api
        var refreshed = false
        while true {
            do {
                try await syncOnce(discovery)
                return
            } catch AccessError.denied {
                try revoke()
                throw SyncError.locked
            } catch SyncError.http(401) {
                needsVerification = true
                onLock()
                guard client.isPilot else { throw SyncError.locked }
                // A crash or ambiguous response during rotation requires a NEW grant.
                requiresAuthorization = true
                try file.record(.reauthorize)
                guard !refreshed else { throw SyncError.locked }
                refreshed = true
                try await client.renewPilot()
                try file.record(.checking)
                requiresAuthorization = false
                // Restart from accounts, then reconcile queued writes before replay.
            } catch SyncError.http(403) {
                needsVerification = true
                throw SyncError.locked
            } catch SyncError.locked {
                if state.deniedCount == nil { needsVerification = true }
                throw SyncError.locked
            }
        }
    }

    private func syncOnce(_ discovery: Discovery) async throws {
        let grant = try await readableGrant()
        guard state.deniedCount == nil else { throw SyncError.locked }
        var authorized = state
        authorized.writable = client.permitsModify && grant.scopes.contains("mail.modify")
        // Only a successful read check can renew the demo offline lease.
        authorized.expires = Date().addingTimeInterval(30 * 86400)
        try save(authorized)
        state = authorized
        needsVerification = false
        let sync = discovery.capabilities.contains("sync")
        if !sync || state.cursor == nil { try await snapshot(sync: sync) }
        if sync {
            do { try await changes() }
            catch SyncError.http(410) {
                try await snapshot(sync: true)
                try await changes()
            }
        }
        if state.writable {
            do { try await flush() }
            catch WriteError.forbidden {
                // Keep the original queue even if the accounts request fails
                // with an HTTP status normally handled as a missing message.
                state.writable = false
                do {
                    _ = try await readableGrant()
                    try commit(state)
                } catch {
                    needsVerification = true
                    throw error
                }
            }
        }
    }

    private func readableGrant() async throws -> Grant {
        let accounts: Items<Grant>
        do { accounts = try await client.request(api + "accounts") }
        catch SyncError.http(403) { throw AccessError.denied }
        guard !accounts.items.isEmpty else { throw AccessError.denied }
        guard accounts.items.count == 1, let grant = accounts.items.first, grant.id == client.account else {
            needsVerification = true
            throw SyncError.invalid
        }
        guard grant.scopes.contains("mail.read") else { throw AccessError.denied }
        return grant
    }

    private func check(_ mail: Letter, id: String, version: Int) throws {
        guard mail.account_id == client.account, mail.id == id, Client.valid(id),
              version > 0, mail.version >= version else { throw SyncError.invalid }
    }

    private func detail(_ id: String, version: Int) async throws -> Letter {
        guard Client.valid(id) else { throw SyncError.invalid }
        let mail: Letter = try await client.request(api + "messages/" + id)
        try check(mail, id: id, version: version)
        guard mail.text != nil, mail.to != nil, mail.cc != nil, mail.attachments != nil else {
            throw SyncError.invalid
        }
        return mail
    }

    private func folders() async throws -> [String: Folder] {
        let page: Items<Folder> = try await client.request(api + "folders", query: ["account_id": client.account])
        var result: [String: Folder] = [:]
        for folder in page.items {
            guard folder.account_id == client.account, Client.valid(folder.id), folder.version > 0,
                  result[folder.id] == nil else { throw SyncError.invalid }
            result[folder.id] = folder
        }
        return result
    }

    private func snapshot(sync: Bool) async throws {
        var next = state
        next.resetIndex()
        var query = ["account_id": client.account, "limit": "50"]
        var visited = Set<String>()
        let now = Date()
        while true {
            let page: Snapshot = try await client.request(api + "messages", query: query)
            for item in page.items {
                try check(item, id: item.id, version: item.version)
                if try next.keep(item, now: now) { next.letters[item.id] = item }
            }
            try next.trim(now: now)
            guard let token = page.next_page else {
                if sync {
                    guard let cursor = page.sync_cursor, Client.valid(cursor) else { throw SyncError.invalid }
                    next.cursor = cursor
                }
                break
            }
            guard Client.valid(token), visited.insert(token).inserted else { throw SyncError.invalid }
            query["page"] = token
        }
        next.folders = try await folders()
        for item in next.letters.values {
            do { next.letters[item.id] = try await detail(item.id, version: item.version) }
            catch SyncError.http(404) { next.letters[item.id] = nil }
        }
        next.pins.formIntersection(next.letters.keys)
        try commit(next)
    }

    private func changes() async throws {
        var visited = Set<String>()
        while let cursor = state.cursor {
            guard visited.insert(cursor).inserted else { throw SyncError.invalid }
            let page: Changes = try await client.request(api + "changes", query: ["cursor": cursor])
            guard Client.valid(page.next_cursor), !page.has_more || !visited.contains(page.next_cursor)
                else { throw SyncError.invalid }
            var next = state
            for event in page.events {
                guard Client.valid(event.id), Client.valid(event.event_id), event.version > 0 else {
                    throw SyncError.invalid
                }
                if !next.events.insert(event.event_id).inserted { continue }
                let id = event.id
                switch event.type {
                case "message.remove", "message.upsert":
                    let known = max(next.letters[id]?.version ?? 0, next.removed[id] ?? 0)
                    guard event.version > known else { continue }
                    if event.type == "message.upsert" {
                        do {
                            let item = try await detail(id, version: event.version)
                            next.letters[id] = item
                            continue
                        } catch SyncError.http(404) { /* No longer visible. */ }
                    }
                    next.removed[id] = event.version
                    next.letters[id] = nil
                    next.pins.remove(id)
                case "folder.upsert", "folder.remove":
                    let known = max(next.folders[id]?.version ?? 0, next.removedFolders[id] ?? 0)
                    guard event.version > known else { continue }
                    if event.type == "folder.upsert", let item = try await folders()[id] {
                        guard item.version >= event.version else { throw SyncError.invalid }
                        next.folders[id] = item
                    } else {
                        next.removedFolders[id] = event.version
                        next.folders[id] = nil
                    }
                default: throw SyncError.invalid
                }
            }
            next.cursor = page.next_cursor
            try next.trim(now: Date())
            try commit(next)
            if !page.has_more { break }
        }
    }

    private func flush() async throws {
        while let op = state.pending.first {
            // Reconcile first, including after a timeout or an expired idempotency key.
            var next = state
            do {
                var mail = try await detail(op.id, version: op.version)
                if !op.matches(mail) {
                    var write = op
                    if write.version != mail.version {
                        write.version = mail.version
                        write.key = UUID().uuidString
                        next.pending[0] = write
                        try commit(next)
                    }
                    guard !needsVerification, cache.deniedCount == nil else { throw SyncError.locked }
                    let result: Letter
                    do {
                        result = try await client.request(api + "messages/" + op.id + "/flags", mutation: write)
                    } catch SyncError.http(403) {
                        // Leave the head operation intact, even if the server still
                        // advertises modify. Only a later sync may resume writes.
                        throw WriteError.forbidden
                    }
                    try check(result, id: op.id, version: write.version)
                    guard op.matches(result) else { throw SyncError.invalid }
                    mail = try await detail(op.id, version: result.version)
                }
                next.letters[op.id] = mail
            } catch SyncError.http(404) {
                next.letters[op.id] = nil
                next.pins.remove(op.id)
            } catch SyncError.http(412) {
                // Reconcile on next refresh. Never reuse a key with a new If-Match.
                let latest = try await detail(op.id, version: op.version)
                next.letters[op.id] = latest
                next.pending[0].version = latest.version
                next.pending[0].key = UUID().uuidString
                try next.trim(now: Date())
                try commit(next)
                throw SyncError.http(412)
            }
            next.pending.removeFirst()
            try next.trim(now: Date())
            try commit(next)
        }
    }
}
