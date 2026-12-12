import XCTest
@testable import LetterRoostCore

final class GoPilotTests: XCTestCase {
    @MainActor
    func testAuthorizedSync() async throws {
        let env = ProcessInfo.processInfo.environment
        guard let raw = env["PILOT_PORT"], let port = UInt16(raw),
              let device = env["PILOT_DEVICE"], let access = env["PILOT_ACCESS"],
              let refresh = env["PILOT_REFRESH"], let scope = env["PILOT_SCOPE"] else {
            throw XCTSkip("Run bash Integration/run.sh /path/to/letterroost-server swift")
        }
        let tokens = Client.Tokens(device_id: device, access_token: access, refresh_token: refresh,
                                   token_type: "Bearer", expires_in: 900, scope: scope)
        let client = try Client(port: port, account: "a", pilot: tokens)
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        let store = try MailSync(root: root, client: client)
        try await store.synchronize()
        XCTAssertTrue(store.cache.writable)
        XCTAssertEqual(Set(store.cache.folders.keys), ["inbox", "sent"])
        XCTAssertEqual(store.cache.letters.count, 51)
        XCTAssertNotNil(store.cache.cursor)
        XCTAssertTrue(store.cache.letters.values.allSatisfy {
            $0.account_id == "a" && $0.text?.contains("Synthetic body") == true &&
            $0.attachments?.first?.name == "x.bin"
        })
        let item = try XCTUnwrap(store.cache.visible.first)
        let draft = Draft(source: .personal, identity: .reader, content: Content(subject: "本机草稿"))
        try store.saveDrafts([draft])
        try store.enqueue(item.id, .read, target: !item.read)
        try store.enqueue(item.id, .starred, target: !item.starred)

        let restarted = try MailSync(root: root, client: client)
        XCTAssertEqual(restarted.cache.pending.count, 2)
        XCTAssertEqual(restarted.cache.drafts, [draft])
        let keys = restarted.cache.pending.map(\.key)
        var locks = 0
        try await restarted.synchronize {
            locks += 1
            XCTAssertTrue(restarted.needsVerification)
            XCTAssertTrue(restarted.cache.drafts.isEmpty && restarted.cache.pending.isEmpty)
            let saved = try? CacheFile(root: root, client: client).load()
            XCTAssertEqual(saved?.drafts, [draft])
            XCTAssertEqual(saved?.pending.map(\.key), keys)
        }
        XCTAssertEqual(locks, 1)
        XCTAssertTrue(restarted.cache.pending.isEmpty)
        try await restarted.synchronize()
        XCTAssertEqual(restarted.cache.events.count, 2)
        let updated = try XCTUnwrap(restarted.cache.letters[item.id])
        XCTAssertEqual(updated.read, !item.read)
        XCTAssertEqual(updated.starred, !item.starred)
        XCTAssertGreaterThan(updated.version, item.version)
        XCTAssertEqual(restarted.cache.drafts, [draft])

        try restarted.enqueue(item.id, .read, target: item.read)
        try await restarted.logoutPilot()
        do {
            try await restarted.synchronize()
            XCTFail("Expected revoked grant")
        } catch SyncError.locked {}
        let locked = try MailSync(root: root, client: client)
        XCTAssertEqual(locked.cache.deniedCount, 1)
        XCTAssertTrue(locked.cache.letters.isEmpty && locked.cache.drafts.isEmpty)
        XCTAssertThrowsError(try locked.saveDrafts([draft]))
    }
}
