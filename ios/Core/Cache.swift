import Foundation
#if canImport(SQLite3)
import SQLite3
#endif

struct Cache: Codable {
    var days = 30
    var capacity = 500
    var pins: Set<String> = []
    var letters: [String: Letter] = [:]
    var folders: [String: Folder] = [:]
    var events: Set<String> = []
    var removed: [String: Int] = [:]
    var removedFolders: [String: Int] = [:]
    var cursor: String?
    var pending: [Mutation] = []
    var drafts: [Draft] = []
    var writable = false
    var deniedCount: Int?
    var expires: Date?

    var visible: [Letter] {
        var result = letters
        for op in pending {
            switch op.flag {
            case .read: result[op.id]?.read = op.target
            case .starred: result[op.id]?.starred = op.target
            }
        }
        return result.values.sorted { $0.received_at > $1.received_at }
    }

    mutating func resetIndex() {
        letters.removeAll()
        folders.removeAll()
        events.removeAll()
        removed.removeAll()
        removedFolders.removeAll()
        cursor = nil
    }

    func keep(_ item: Letter, now: Date) throws -> Bool {
        if pins.contains(item.id) { return true }
        return try item.date() >= now.addingTimeInterval(-Double(days) * 86400)
    }

    mutating func trim(now: Date) throws {
        let sorted = try letters.values.map { (try $0.date(), $0) }.sorted { $0.0 > $1.0 }
        var free = capacity
        for (_, mail) in sorted where !pins.contains(mail.id) {
            if try keep(mail, now: now), free > 0 {
                free -= 1
            } else {
                letters[mail.id] = nil
            }
        }
    }
}

// A single SQLite row is one atomic page checkpoint, including cursor and pending writes.
// Never place headers or authentication data in this record.
struct CacheFile {
    let file: URL

    // Separate from the checkpoint: a failed database rewrite cannot reopen the mailbox.
    enum Access: Codable, Equatable {
        case allowed, checking, reauthorize, denied(Int), scrubbed(Int)
    }

    private var accessFile: URL { file.appendingPathExtension("access") }

    func accessState() throws -> Access {
        do { return try JSONDecoder().decode(Access.self, from: Data(contentsOf: accessFile)) }
        catch let error as CocoaError where error.code == .fileReadNoSuchFile { return .allowed }
    }

    func record(_ access: Access) throws {
        try JSONEncoder().encode(access).write(to: accessFile, options: .atomic)
    }

    init(root: URL, client: Client) throws {
        var directory = root.appendingPathComponent("loopback-\(client.port)-hub", isDirectory: true)
        if client.isPilot { directory.appendPathComponent("pilot", isDirectory: true) }
        // Hex also distinguishes case on case-insensitive volumes.
        for id in [client.grant, client.account] {
            let encoded = id.utf8.map { String(format: "%02x", $0) }.joined()
            for offset in stride(from: 0, to: encoded.count, by: 120) {
                directory.appendPathComponent(String(encoded.dropFirst(offset).prefix(120)), isDirectory: true)
            }
            directory.appendPathComponent("scope", isDirectory: true)
        }
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        #if os(iOS)
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try directory.setResourceValues(values)
        try FileManager.default.setAttributes([.protectionKey: FileProtectionType.complete],
                                              ofItemAtPath: directory.path)
        #endif
        file = directory.appendingPathComponent("mail.db")
    }

    #if canImport(SQLite3)
    private func access<T>(_ work: (OpaquePointer) throws -> T) throws -> T {
        var handle: OpaquePointer?
        defer { sqlite3_close(handle) }
        guard sqlite3_open(file.path, &handle) == SQLITE_OK, let db = handle,
              sqlite3_exec(db, """
                PRAGMA secure_delete=ON;
                CREATE TABLE IF NOT EXISTS mailbox (id INTEGER PRIMARY KEY, state BLOB NOT NULL);
                """, nil, nil, nil) == SQLITE_OK else { throw SyncError.disk }
        return try work(db)
    }

    func load() throws -> Cache {
        try access { db in
            var statement: OpaquePointer?
            defer { sqlite3_finalize(statement) }
            guard sqlite3_prepare_v2(db, "SELECT state FROM mailbox WHERE id=1", -1, &statement, nil)
                    == SQLITE_OK else { throw SyncError.disk }
            let result = sqlite3_step(statement)
            if result == SQLITE_DONE { return Cache() }
            guard result == SQLITE_ROW, let bytes = sqlite3_column_blob(statement, 0) else { throw SyncError.disk }
            let data = Data(bytes: bytes, count: Int(sqlite3_column_bytes(statement, 0)))
            return try JSONDecoder().decode(Cache.self, from: data)
        }
    }

    func save(_ cache: Cache) throws {
        let data = try JSONEncoder().encode(cache)
        try access { db in
            try data.withUnsafeBytes { (bytes: UnsafeRawBufferPointer) in
                var statement: OpaquePointer?
                defer { sqlite3_finalize(statement) }
                guard sqlite3_prepare_v2(db, "REPLACE INTO mailbox VALUES(1,?)", -1, &statement, nil) == SQLITE_OK,
                      sqlite3_bind_blob64(statement, 1, bytes.baseAddress, UInt64(bytes.count), nil) == SQLITE_OK,
                      sqlite3_step(statement) == SQLITE_DONE else { throw SyncError.disk }
            }
        }
    }
    #else
    // SwiftPM hosts without an SQLite module exercise the same checkpoint format.
    func load() throws -> Cache {
        guard FileManager.default.fileExists(atPath: file.path) else { return Cache() }
        return try JSONDecoder().decode(Cache.self, from: Data(contentsOf: file))
    }

    func save(_ cache: Cache) throws {
        try JSONEncoder().encode(cache).write(to: file, options: .atomic)
    }
    #endif
}
