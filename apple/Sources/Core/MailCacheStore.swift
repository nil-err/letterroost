import Foundation

public struct CachedBucketPayload: Codable, Equatable, Sendable {
    public let rows: [MailItem]
    public let total: Int
    public let lastAccessedAt: Date

    public init(rows: [MailItem], total: Int, lastAccessedAt: Date) {
        self.rows = rows
        self.total = total
        self.lastAccessedAt = lastAccessedAt
    }
}

private struct CacheEnvelope<T: Codable & Sendable>: Codable, Sendable {
    let schemaVersion: Int
    let origin: String
    let subjectId: String
    let sessionId: String
    let cachedAt: Date
    let payload: T
}

/// Partitioned read-only snapshot cache.
/// Security invariants:
/// 1. Partitioned by `(origin, subjectId)` directory AND verified against `(origin, subjectId, sessionId)` envelope.
/// 2. Max 12 list buckets × 40 rows, max 4 MiB total per partition (LRU eviction).
/// 3. Work accounts (and unknown sensitivity accounts) NEVER persist `snippet`.
/// 4. Bodies (`textBody`, `sanitizedHtml`), drafts, attachments, and credentials are NEVER written to disk.
/// 5. Directory permissions `0700`, files `0600`, `isExcludedFromBackup = true`.
public actor MailCacheStore {
    public static let schemaVersion = 2
    public static let maxBuckets = 12
    public static let maxRowsPerBucket = 40
    public static let maxPartitionBytes: Int64 = 4 * 1024 * 1024

    private let rootURL: URL
    private let fileManager = FileManager.default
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
        if let maxGen = revokedMaxGenByPartition[key], scope.sessionGen <= maxGen {
            return true
        }
        return false
    }

    private func partitionDirectory(origin: String, subjectId: String) -> URL {
        rootURL
            .appendingPathComponent(SiteURL.shortSHA256(origin), isDirectory: true)
            .appendingPathComponent(SiteURL.shortSHA256(subjectId.lowercased()), isDirectory: true)
    }

    private func bucketsDirectory(origin: String, subjectId: String) -> URL {
        partitionDirectory(origin: origin, subjectId: subjectId)
            .appendingPathComponent("buckets", isDirectory: true)
    }

    private func ensureSecureDirectory(_ url: URL) throws {
        if !fileManager.fileExists(atPath: url.path) {
            try fileManager.createDirectory(
                at: url,
                withIntermediateDirectories: true,
                attributes: [.posixPermissions: 0o700]
            )
        } else {
            try? fileManager.setAttributes([.posixPermissions: 0o700], ofItemAtPath: url.path)
        }
        var mutable = url
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try? mutable.setResourceValues(values)
    }

    private func writeSecureFile<T: Codable & Sendable>(_ envelope: CacheEnvelope<T>, to fileURL: URL) throws {
        try ensureSecureDirectory(fileURL.deletingLastPathComponent())
        let data = try JSONEncoder().encode(envelope)
        try data.write(to: fileURL, options: [.atomic])
        try? fileManager.setAttributes([.posixPermissions: 0o600], ofItemAtPath: fileURL.path)
        var mutable = fileURL
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try? mutable.setResourceValues(values)
    }

    private func readVerifiedEnvelope<T: Codable & Sendable>(
        _ type: T.Type,
        from fileURL: URL,
        scope: SessionScope
    ) -> CacheEnvelope<T>? {
        guard let data = try? Data(contentsOf: fileURL),
              let envelope = try? JSONDecoder().decode(CacheEnvelope<T>.self, from: data) else {
            try? fileManager.removeItem(at: fileURL)
            return nil
        }
        guard envelope.schemaVersion == Self.schemaVersion,
              envelope.origin == scope.origin,
              envelope.subjectId == scope.subjectId,
              envelope.sessionId == scope.sessionId else {
            return nil
        }
        return envelope
    }

    // MARK: - Navigation Tree

    public func saveNavigation(_ nav: MailNavigation, scope: SessionScope, now: Date = Date()) {
        guard !isRevoked(scope) else { return }
        let dir = partitionDirectory(origin: scope.origin, subjectId: scope.subjectId)
        let url = dir.appendingPathComponent("nav.json", isDirectory: false)
        let envelope = CacheEnvelope(
            schemaVersion: Self.schemaVersion,
            origin: scope.origin,
            subjectId: scope.subjectId,
            sessionId: scope.sessionId,
            cachedAt: now,
            payload: nav
        )
        try? writeSecureFile(envelope, to: url)
    }

    public func loadNavigation(scope: SessionScope) -> MailNavigation? {
        guard !isRevoked(scope) else { return nil }
        let url = partitionDirectory(origin: scope.origin, subjectId: scope.subjectId)
            .appendingPathComponent("nav.json", isDirectory: false)
        return readVerifiedEnvelope(MailNavigation.self, from: url, scope: scope)?.payload
    }

    // MARK: - List Buckets

    public func saveBucket(
        filter: MailFilter,
        rows: [MailItem],
        total: Int,
        workAccountIDs: Set<String>,
        scope: SessionScope,
        now: Date = Date()
    ) {
        guard filter.isCacheable, !isRevoked(scope) else { return }
        let sanitized = rows
            .prefix(Self.maxRowsPerBucket)
            .map { $0.redactedForCache(workAccountIDs: workAccountIDs) }
        let payload = CachedBucketPayload(rows: sanitized, total: total, lastAccessedAt: now)
        let envelope = CacheEnvelope(
            schemaVersion: Self.schemaVersion,
            origin: scope.origin,
            subjectId: scope.subjectId,
            sessionId: scope.sessionId,
            cachedAt: now,
            payload: payload
        )
        let dir = bucketsDirectory(origin: scope.origin, subjectId: scope.subjectId)
        let fileURL = dir.appendingPathComponent("\(filter.cacheBucketKey).json", isDirectory: false)
        try? writeSecureFile(envelope, to: fileURL)
        enforceLimits(origin: scope.origin, subjectId: scope.subjectId, scope: scope)
    }

    public func loadBucket(filter: MailFilter, scope: SessionScope, now: Date = Date()) -> CachedBucketPayload? {
        guard filter.isCacheable, !isRevoked(scope) else { return nil }
        let dir = bucketsDirectory(origin: scope.origin, subjectId: scope.subjectId)
        let fileURL = dir.appendingPathComponent("\(filter.cacheBucketKey).json", isDirectory: false)
        guard let envelope = readVerifiedEnvelope(CachedBucketPayload.self, from: fileURL, scope: scope) else {
            return nil
        }
        // Touch access timestamp on read for LRU ordering.
        let touched = CachedBucketPayload(
            rows: envelope.payload.rows,
            total: envelope.payload.total,
            lastAccessedAt: now
        )
        let refreshed = CacheEnvelope(
            schemaVersion: Self.schemaVersion,
            origin: scope.origin,
            subjectId: scope.subjectId,
            sessionId: scope.sessionId,
            cachedAt: envelope.cachedAt,
            payload: touched
        )
        try? writeSecureFile(refreshed, to: fileURL)
        return touched
    }

    private func enforceLimits(origin: String, subjectId: String, scope: SessionScope) {
        let dir = bucketsDirectory(origin: origin, subjectId: subjectId)
        guard let urls = try? fileManager.contentsOfDirectory(
            at: dir,
            includingPropertiesForKeys: [.fileSizeKey, .contentModificationDateKey],
            options: [.skipsHiddenFiles]
        ) else { return }

        struct Entry {
            let url: URL
            let accessedAt: Date
            let size: Int64
        }

        var entries: [Entry] = []
        for url in urls where url.pathExtension == "json" {
            let size = Int64((try? url.resourceValues(forKeys: [.fileSizeKey]).fileSize) ?? 0)
            let accessed: Date
            if let env = readVerifiedEnvelope(CachedBucketPayload.self, from: url, scope: scope) {
                accessed = env.payload.lastAccessedAt
            } else {
                accessed = (try? url.resourceValues(forKeys: [.contentModificationDateKey]).contentModificationDate) ?? .distantPast
            }
            entries.append(Entry(url: url, accessedAt: accessed, size: size))
        }

        // Oldest first so we can evict from the front.
        entries.sort { $0.accessedAt < $1.accessedAt }

        while entries.count > Self.maxBuckets {
            let oldest = entries.removeFirst()
            try? fileManager.removeItem(at: oldest.url)
        }

        var totalBytes = directorySize(partitionDirectory(origin: origin, subjectId: subjectId))
        while totalBytes > Self.maxPartitionBytes, !entries.isEmpty {
            let oldest = entries.removeFirst()
            try? fileManager.removeItem(at: oldest.url)
            totalBytes = max(0, totalBytes - oldest.size)
        }
    }

    // MARK: - Maintenance & Cleanup

    public func revoke(scope: SessionScope) {
        revokedSessionIDs.insert(scope.sessionId)
        let key = partitionKey(origin: scope.origin, subjectId: scope.subjectId)
        revokedMaxGenByPartition[key] = max(revokedMaxGenByPartition[key] ?? 0, scope.sessionGen)
        clearPartition(origin: scope.origin, subjectId: scope.subjectId)
    }

    public func clearPartition(origin: String, subjectId: String) {
        let dir = partitionDirectory(origin: origin, subjectId: subjectId)
        if fileManager.fileExists(atPath: dir.path) {
            try? fileManager.removeItem(at: dir)
        }
    }

    public func clearAll() {
        if fileManager.fileExists(atPath: rootURL.path) {
            try? fileManager.removeItem(at: rootURL)
        }
    }

    public func totalBytes(origin: String, subjectId: String) -> Int64 {
        directorySize(partitionDirectory(origin: origin, subjectId: subjectId))
    }

    public func bucketCount(origin: String, subjectId: String) -> Int {
        let dir = bucketsDirectory(origin: origin, subjectId: subjectId)
        let urls = (try? fileManager.contentsOfDirectory(at: dir, includingPropertiesForKeys: nil, options: [.skipsHiddenFiles])) ?? []
        return urls.filter { $0.pathExtension == "json" }.count
    }

    private func directorySize(_ dir: URL) -> Int64 {
        guard let enumerator = fileManager.enumerator(
            at: dir,
            includingPropertiesForKeys: [.isRegularFileKey, .fileSizeKey],
            options: []
        ) else { return 0 }
        var total: Int64 = 0
        for case let fileURL as URL in enumerator {
            guard let values = try? fileURL.resourceValues(forKeys: [.isRegularFileKey, .fileSizeKey]),
                  values.isRegularFile == true else { continue }
            total += Int64(values.fileSize ?? 0)
        }
        return total
    }
}
