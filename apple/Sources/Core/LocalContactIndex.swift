import Foundation

public struct ContactEntry: Codable, Identifiable, Equatable, Hashable, Sendable {
    public var id: String { address.lowercased() }
    public let address: String
    public var name: String
    public var lastSeenAt: Date
    public var hitCount: Int

    public init(address: String, name: String = "", lastSeenAt: Date = Date(), hitCount: Int = 1) {
        self.address = address
        self.name = name
        self.lastSeenAt = lastSeenAt
        self.hitCount = hitCount
    }

    public var formattedAddress: String {
        MailAddress(address: address, name: name.isEmpty ? nil : name).formatted
    }
}

private struct ContactEnvelope: Codable, Sendable {
    let schemaVersion: Int
    let origin: String
    let subjectId: String
    let sessionId: String
    let entries: [ContactEntry]
}

/// Partitioned local contact autocomplete index (max 500 entries, bound to `(origin, subjectId, sessionId)`).
/// P1-11 fix: Tracks revoked `sessionId` and highest revoked `sessionGen` per `(origin, subjectId)` partition
/// so late/interleaved `ingest` or `load` calls for a logged-out scope can NEVER resurrect or persist contacts.
public actor LocalContactIndex {
    public static let maxEntries = 500
    public static let schemaVersion = 1

    private let rootURL: URL
    private let fileManager = FileManager.default
    private var activeScope: SessionScope?
    private var entriesByLowerAddress: [String: ContactEntry] = [:]
    private var revokedSessionIDs = Set<String>()
    private var revokedMaxGenByPartition: [String: UInt64] = [:]

    public init(baseDirectory: URL? = nil) {
        if let baseDirectory {
            self.rootURL = baseDirectory.appendingPathComponent("LetterRoostCache", isDirectory: true)
        } else {
            let caches = FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask).first
                ?? FileManager.default.temporaryDirectory
            self.rootURL = caches.appendingPathComponent("LetterRoostCache", isDirectory: true)
        }
    }

    private func partitionKey(origin: String, subjectId: String) -> String {
        "\(origin)|\(subjectId.lowercased())"
    }

    private func isRevoked(_ scope: SessionScope) -> Bool {
        if revokedSessionIDs.contains(scope.sessionId) {
            return true
        }
        let key = partitionKey(origin: scope.origin, subjectId: scope.subjectId)
        if let maxRevokedGen = revokedMaxGenByPartition[key], scope.sessionGen <= maxRevokedGen {
            return true
        }
        return false
    }

    private func fileURL(origin: String, subjectId: String) -> URL {
        rootURL
            .appendingPathComponent(SiteURL.shortSHA256(origin), isDirectory: true)
            .appendingPathComponent(SiteURL.shortSHA256(subjectId.lowercased()), isDirectory: true)
            .appendingPathComponent("contacts.json", isDirectory: false)
    }

    public func load(scope: SessionScope) {
        guard !isRevoked(scope) else { return }
        activeScope = scope
        entriesByLowerAddress = [:]
        let url = fileURL(origin: scope.origin, subjectId: scope.subjectId)
        guard let data = try? Data(contentsOf: url),
              let envelope = try? JSONDecoder().decode(ContactEnvelope.self, from: data),
              envelope.schemaVersion == Self.schemaVersion,
              envelope.origin == scope.origin,
              envelope.subjectId == scope.subjectId,
              envelope.sessionId == scope.sessionId else {
            return
        }
        for entry in envelope.entries.prefix(Self.maxEntries) {
            entriesByLowerAddress[entry.address.lowercased()] = entry
        }
    }

    public func ingest(messages: [MailItem], scope: SessionScope, now: Date = Date()) {
        guard !isRevoked(scope) else { return }
        if activeScope != scope {
            load(scope: scope)
        }
        guard !isRevoked(scope) else { return }
        var changed = false
        for item in messages {
            let seenAt = item.date ?? now
            if let fromList = item.from {
                for addr in fromList {
                    if upsert(address: addr.address, name: addr.name ?? "", seenAt: seenAt) {
                        changed = true
                    }
                }
            } else if !item.fromText.isEmpty {
                for token in RecipientParser.parseList(item.fromText) where token.isValid {
                    if upsert(address: token.address, name: token.displayName ?? "", seenAt: seenAt) {
                        changed = true
                    }
                }
            }
            if let toList = item.to {
                for addr in toList {
                    if upsert(address: addr.address, name: addr.name ?? "", seenAt: seenAt) {
                        changed = true
                    }
                }
            } else if !item.toText.isEmpty {
                for token in RecipientParser.parseList(item.toText) where token.isValid {
                    if upsert(address: token.address, name: token.displayName ?? "", seenAt: seenAt) {
                        changed = true
                    }
                }
            }
            if let ccList = item.cc {
                for addr in ccList {
                    if upsert(address: addr.address, name: addr.name ?? "", seenAt: seenAt) {
                        changed = true
                    }
                }
            }
        }
        if changed {
            pruneIfNeeded()
            persist(scope: scope)
        }
    }

    @discardableResult
    public func ingest(addresses: [MailAddress], scope: SessionScope, now: Date = Date()) -> Int {
        guard !isRevoked(scope) else { return 0 }
        if activeScope != scope {
            load(scope: scope)
        }
        guard !isRevoked(scope) else { return 0 }
        var changed = false
        for addr in addresses {
            if upsert(address: addr.address, name: addr.name ?? "", seenAt: now) {
                changed = true
            }
        }
        if changed {
            pruneIfNeeded()
            persist(scope: scope)
        }
        return entriesByLowerAddress.count
    }

    private func upsert(address rawAddress: String, name rawName: String, seenAt: Date) -> Bool {
        let addr = rawAddress.trimmingCharacters(in: .whitespacesAndNewlines)
        guard RecipientParser.isValidEmail(addr) else { return false }
        let key = addr.lowercased()
        let cleanName = rawName.trimmingCharacters(in: .whitespacesAndNewlines)
        if var existing = entriesByLowerAddress[key] {
            existing.hitCount += 1
            if seenAt > existing.lastSeenAt {
                existing.lastSeenAt = seenAt
            }
            if !cleanName.isEmpty && existing.name.isEmpty {
                existing.name = cleanName
            }
            entriesByLowerAddress[key] = existing
        } else {
            entriesByLowerAddress[key] = ContactEntry(
                address: addr,
                name: cleanName,
                lastSeenAt: seenAt,
                hitCount: 1
            )
        }
        return true
    }

    private func pruneIfNeeded() {
        guard entriesByLowerAddress.count > Self.maxEntries else { return }
        let sorted = entriesByLowerAddress.values.sorted { lhs, rhs in
            if lhs.lastSeenAt != rhs.lastSeenAt { return lhs.lastSeenAt > rhs.lastSeenAt }
            return lhs.hitCount > rhs.hitCount
        }
        entriesByLowerAddress = Dictionary(
            uniqueKeysWithValues: sorted.prefix(Self.maxEntries).map { ($0.address.lowercased(), $0) }
        )
    }

    private func persist(scope: SessionScope) {
        guard !isRevoked(scope) else { return }
        let url = fileURL(origin: scope.origin, subjectId: scope.subjectId)
        let dir = url.deletingLastPathComponent()
        try? fileManager.createDirectory(at: dir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        let envelope = ContactEnvelope(
            schemaVersion: Self.schemaVersion,
            origin: scope.origin,
            subjectId: scope.subjectId,
            sessionId: scope.sessionId,
            entries: Array(entriesByLowerAddress.values)
        )
        guard let data = try? JSONEncoder().encode(envelope) else { return }
        try? data.write(to: url, options: [.atomic])
        try? fileManager.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
        var mutable = url
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try? mutable.setResourceValues(values)
    }

    public func suggest(
        query rawQuery: String,
        excluding: Set<String> = [],
        scope: SessionScope,
        limit: Int = 5
    ) -> [ContactEntry] {
        guard !isRevoked(scope) else { return [] }
        if activeScope != scope {
            load(scope: scope)
        }
        let q = rawQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !q.isEmpty else { return [] }
        let excludedLower = Set(excluding.map { $0.lowercased() })

        let matched = entriesByLowerAddress.values.filter { entry in
            let lowerAddr = entry.address.lowercased()
            if excludedLower.contains(lowerAddr) { return false }
            return lowerAddr.contains(q) || entry.name.lowercased().contains(q)
        }

        let ranked = matched.sorted { lhs, rhs in
            let lPrefix = lhs.address.lowercased().hasPrefix(q) || lhs.name.lowercased().hasPrefix(q)
            let rPrefix = rhs.address.lowercased().hasPrefix(q) || rhs.name.lowercased().hasPrefix(q)
            if lPrefix != rPrefix { return lPrefix }
            if lhs.hitCount != rhs.hitCount { return lhs.hitCount > rhs.hitCount }
            return lhs.lastSeenAt > rhs.lastSeenAt
        }
        return Array(ranked.prefix(limit))
    }

    public func count(scope: SessionScope) -> Int {
        guard !isRevoked(scope) else { return 0 }
        if activeScope != scope {
            load(scope: scope)
        }
        return entriesByLowerAddress.count
    }

    /// Permanently revokes `scope` (sessionId + generation watermark) and wipes its partition on disk.
    public func revoke(scope: SessionScope) {
        revokedSessionIDs.insert(scope.sessionId)
        let key = partitionKey(origin: scope.origin, subjectId: scope.subjectId)
        revokedMaxGenByPartition[key] = max(revokedMaxGenByPartition[key] ?? 0, scope.sessionGen)
        clearPartition(origin: scope.origin, subjectId: scope.subjectId)
    }

    public func clearPartition(origin: String, subjectId: String) {
        if activeScope?.origin == origin && activeScope?.subjectId == subjectId {
            entriesByLowerAddress = [:]
            activeScope = nil
        }
        let url = fileURL(origin: origin, subjectId: subjectId)
        try? fileManager.removeItem(at: url)
    }

    public func clearAll() {
        entriesByLowerAddress = [:]
        activeScope = nil
    }
}
