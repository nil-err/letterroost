import XCTest
@testable import LetterRoostCore

final class SyncTests: XCTestCase {
    private func port() throws -> UInt16 {
        guard let value = ProcessInfo.processInfo.environment["LETTERROOST_PORT"],
              let number = UInt16(value) else {
            throw XCTSkip("Run python3 -B Stub/check.py --swift to start the local fixture")
        }
        return number
    }

    private func directory() -> URL {
        FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
    }

    func testGrantAndAccountSeparation() throws {
        let root = directory()
        let client = try Client(port: 12345, account: "a1", grant: "demo")
        let file = try CacheFile(root: root, client: client)
        var state = Cache()
        state.cursor = "c1"
        state.pending.append(Mutation(id: "m1", flag: .read, target: true, version: 1))
        try file.save(state)
        XCTAssertEqual(try file.load().pending.first?.key, state.pending.first?.key)
        for other in [
            try Client(port: 12345, account: "a2", grant: "demo"),
            try Client(port: 12345, account: "a1", grant: "Demo"),
            try Client(port: 12346, account: "a1", grant: "demo")
        ] {
            XCTAssertNil(try CacheFile(root: root, client: other).load().cursor)
        }
        XCTAssertThrowsError(try Client(port: 12345, account: "../a1", grant: "demo"))
    }

    @MainActor
    func testSnapshotOfflineRecoveryAndEviction() async throws {
        let client = try Client(port: port(), account: "a1", grant: "expired")
        let root = directory()
        let store = try MailSync(root: root, client: client)
        try await store.synchronize()
        XCTAssertEqual(store.cache.days, 30)
        XCTAssertEqual(Set(store.cache.letters.keys), ["m1", "new"])
        XCTAssertEqual(store.cache.removed["gone"], 2)
        XCTAssertEqual(store.cache.cursor, "c3")
        XCTAssertEqual(store.cache.events.count, 3)
        XCTAssertEqual(store.cache.letters["m1"]?.remote_state, "removed")
        try store.enqueue("m1", .read, target: true)
        try store.enqueue("m1", .starred, target: true)
        try store.enqueue("m1", .read, target: false)
        let draft = Draft(source: .personal, identity: .reader, content: Content(subject: "未提交"))
        try store.saveDrafts([draft])
        let restarted = try MailSync(root: root, client: client)
        XCTAssertEqual(restarted.cache.pending.count, 3)
        XCTAssertEqual(restarted.cache.visible.first { $0.id == "m1" }?.starred, true)
        XCTAssertEqual(restarted.cache.visible.first { $0.id == "m1" }?.read, false)
        try await restarted.synchronize() // c3 returns 410 once
        XCTAssertEqual(restarted.cache.letters["m1"]?.version, 4)
        XCTAssertTrue(restarted.cache.pending.isEmpty)
        XCTAssertEqual(restarted.cache.drafts, [draft])
        try restarted.configure(days: 90)
        XCTAssertNil(restarted.cache.cursor)
        try await restarted.synchronize()
        try restarted.pin("old", enabled: true)
        try restarted.configure(days: 7, capacity: 1)
        XCTAssertEqual(restarted.cache.letters.count, 2)
        XCTAssertNotNil(restarted.cache.letters["old"])
        try restarted.pin("old", enabled: false)
        XCTAssertNil(restarted.cache.letters["old"])
        let id = try XCTUnwrap(restarted.cache.letters.keys.first)
        try restarted.enqueue(id, .read, target: true)
        try restarted.clearCache()
        XCTAssertTrue(restarted.cache.letters.isEmpty)
        XCTAssertEqual(restarted.cache.pending.count, 1)
        XCTAssertEqual(restarted.cache.drafts, [draft])
    }

    @MainActor
    func testPartialPageAndForeignData() async throws {
        let root = directory()
        let client = try Client(port: port(), account: "a1", grant: "interrupted")
        let store = try MailSync(root: root, client: client)
        do { try await store.synchronize(); XCTFail("Expected interrupted changes") }
        catch SyncError.http(503) {}
        let resumed = try MailSync(root: root, client: client)
        XCTAssertEqual(resumed.cache.cursor, "c2")
        XCTAssertNil(resumed.cache.letters["gone"])
        try await resumed.synchronize()
        XCTAssertEqual(resumed.cache.cursor, "c3")
        XCTAssertNotNil(resumed.cache.letters["new"])
        let foreign = try MailSync(root: root, client: Client(port: port(), account: "a1", grant: "foreign"))
        do { try await foreign.synchronize(); XCTFail("Expected wrong account") }
        catch SyncError.invalid {}
        XCTAssertNil(foreign.cache.cursor)
        XCTAssertTrue(foreign.cache.letters.isEmpty)
    }

    @MainActor
    func testAmbiguousWriteReconcilesAfterRelaunch() async throws {
        let client = try Client(port: port(), account: "a1", grant: "lost")
        let root = directory()
        let store = try MailSync(root: root, client: client)
        try await store.synchronize()
        try store.enqueue("m1", .read, target: true)
        do { try await store.synchronize(); XCTFail("Expected lost response") }
        catch SyncError.http(503) {}
        let restarted = try MailSync(root: root, client: client)
        XCTAssertEqual(restarted.cache.pending.count, 1)
        try await restarted.synchronize()
        XCTAssertEqual(restarted.cache.letters["m1"]?.version, 2)
        XCTAssertEqual(restarted.cache.letters["m1"]?.read, true)
        XCTAssertTrue(restarted.cache.pending.isEmpty)
    }

    @MainActor
    func testConflictChangesKeyAndPreservesIntent() async throws {
        let client = try Client(port: port(), account: "a1", grant: "conflict")
        let sync = try MailSync(root: directory(), client: client)
        try await sync.synchronize()
        try sync.enqueue("m1", .starred, target: true)
        let key = sync.cache.pending.first?.key
        do { try await sync.synchronize(); XCTFail("Expected conflict") }
        catch SyncError.http(412) {}
        XCTAssertNotEqual(sync.cache.pending.first?.key, key)
        XCTAssertEqual(sync.cache.pending.first?.version, 2)
        try await sync.synchronize()
        XCTAssertTrue(sync.cache.pending.isEmpty)
        XCTAssertEqual(sync.cache.letters["m1"]?.starred, true)
    }

    @MainActor
    func testRevocationSurvivesRelaunch() async throws {
        let client = try Client(port: port(), account: "a1", grant: "revoked")
        let root = directory()
        let store = try MailSync(root: root, client: client)
        try await store.synchronize()
        try store.enqueue("m1", .read, target: true)
        try store.saveDrafts([Draft(source: .personal, identity: .reader, content: Content())])
        do { try await store.synchronize(); XCTFail("Expected revocation") }
        catch SyncError.locked {}
        let cache = try CacheFile(root: root, client: client).load()
        XCTAssertEqual(cache.deniedCount, 1)
        XCTAssertTrue(cache.letters.isEmpty && cache.folders.isEmpty && cache.pending.isEmpty)
        XCTAssertTrue(cache.drafts.isEmpty && cache.events.isEmpty && cache.removed.isEmpty)
        XCTAssertNil(cache.cursor)
        let restarted = try MailSync(root: root, client: client)
        XCTAssertThrowsError(try restarted.enqueue("m1", .read, target: true))
    }

    @MainActor
    func testExpiredLeaseLocksEvenWithoutHTTP() async throws {
        let client = try Client(port: 12345, account: "a1", grant: "demo")
        let root = directory()
        let file = try CacheFile(root: root, client: client)
        var state = Cache()
        state.expires = Date.distantPast
        state.cursor = "c3"
        state.drafts = [Draft(source: .personal, identity: .reader, content: Content())]
        try file.save(state)
        let sync = try MailSync(root: root, client: client)
        XCTAssertTrue(sync.needsVerification)
        XCTAssertTrue(sync.cache.drafts.isEmpty)
        XCTAssertThrowsError(try sync.saveDrafts([]))
        XCTAssertEqual(try file.load().cursor, "c3")
        XCTAssertEqual(try file.load().drafts, state.drafts)
        XCTAssertTrue(try MailSync(root: root, client: client).needsVerification)
    }

    func testRevocationDismissesReviewAndDoesNotSendMailto() throws {
        var box = Mailbox()
        box.open(Mailto.sample)
        let snapshot = try XCTUnwrap(box.active)
        box.lock(.personal)
        XCTAssertNil(box.active)
        XCTAssertFalse(box.simulateConfirmed(snapshot))
        XCTAssertTrue(box.messages.allSatisfy { $0.owner.account == .studio })
        XCTAssertTrue(box.drafts.isEmpty)
    }
}

extension SyncTests {
    @MainActor
    func testFailedScrubBlocksOfflineRestoreAndRetriesAcrossLaunches() async throws {
        let client = try Client(port: 12345, account: "a1", grant: "scrub")
        let root = directory()
        let file = try CacheFile(root: root, client: client)
        var state = Cache()
        state.cursor = "c1"
        state.pending = [Mutation(id: "m1", flag: .read, target: true, version: 1)]
        state.drafts = [Draft(source: nil, identity: .reader, content: Content(body: "离线草稿"))]
        try file.save(state)
        let fail: (Cache) throws -> Void = { _ in throw SyncError.disk }
        let sync = try MailSync(root: root, client: client, save: fail)
        XCTAssertThrowsError(try sync.revoke())
        XCTAssertTrue(sync.cleanupPending)
        XCTAssertEqual(try file.accessState(), .denied(1))
        XCTAssertEqual(try file.load().drafts, state.drafts) // stale checkpoint really exists

        let offline = try MailSync(root: root, client: client, save: fail)
        XCTAssertTrue(offline.cleanupPending)
        XCTAssertTrue(offline.cache.drafts.isEmpty)
        XCTAssertTrue(offline.cache.pending.isEmpty)
        XCTAssertNil(offline.cache.cursor)
        XCTAssertEqual(offline.cache.deniedCount, 1)
        XCTAssertThrowsError(try offline.saveDrafts(state.drafts))
        XCTAssertThrowsError(try offline.maintain())

        let recovered = try MailSync(root: root, client: client)
        XCTAssertFalse(recovered.cleanupPending)
        XCTAssertEqual(try file.accessState(), .scrubbed(1))
        XCTAssertEqual(recovered.cache.deniedCount, 1)
        XCTAssertTrue(try file.load().drafts.isEmpty)
        XCTAssertNil(try file.load().cursor)
        XCTAssertEqual(try MailSync(root: root, client: client).cache.deniedCount, 1)
    }

    @MainActor
    func testInterruptedAuthorizationCheckDoesNotRestoreOffline() async throws {
        let client = try Client(port: 12345, account: "a1", grant: "checking")
        let root = directory()
        let file = try CacheFile(root: root, client: client)
        var state = Cache()
        state.drafts = [Draft(source: nil, identity: .reader, content: Content(body: "待核权"))]
        try file.save(state)
        try file.record(.checking)
        let offline = try MailSync(root: root, client: client)
        XCTAssertTrue(offline.needsVerification)
        XCTAssertTrue(offline.cache.drafts.isEmpty)
        XCTAssertThrowsError(try offline.saveDrafts([]))
        XCTAssertEqual(try file.load().drafts, state.drafts)
    }

    @MainActor
    func testPatchForbiddenRechecksReadBeforeDiscardingAnything() async throws {
        for grant in ["readonly", "lostread", "recheck"] {
            let root = directory()
            let client = try Client(port: port(), account: "a1", grant: grant)
            let sync = try MailSync(root: root, client: client)
            try await sync.synchronize()
            let draft = Draft(source: nil, identity: .reader, content: Content(body: "保留"))
            try sync.saveDrafts([draft])
            try sync.enqueue("m1", .read, target: true)
            try sync.enqueue("m1", .starred, target: true)
            let keys = sync.cache.pending.map(\.key)
            do {
                try await sync.synchronize()
                XCTAssertEqual(grant, "readonly")
            } catch SyncError.locked {
                XCTAssertEqual(grant, "lostread")
            } catch SyncError.http(503) {
                XCTAssertEqual(grant, "recheck")
            }

            let restarted = try MailSync(root: root, client: client)
            if grant == "lostread" {
                XCTAssertEqual(restarted.cache.deniedCount, 2)
                XCTAssertTrue(restarted.cache.drafts.isEmpty)
                XCTAssertTrue(restarted.cache.letters.isEmpty)
                continue
            }
            if grant == "recheck" {
                XCTAssertTrue(restarted.needsVerification)
                XCTAssertTrue(restarted.cache.drafts.isEmpty)
                try await restarted.synchronize()
            }
            XCTAssertNil(restarted.cache.deniedCount)
            XCTAssertFalse(restarted.cache.writable)
            XCTAssertNotNil(restarted.cache.letters["m1"])
            XCTAssertEqual(restarted.cache.drafts, [draft])
            XCTAssertEqual(restarted.cache.pending.map(\.key), keys)
            XCTAssertThrowsError(try restarted.enqueue("m1", .read, target: false))
        }
    }

    @MainActor
    func testMoveDraftCommitsDestinationBeforeSourceRemoval() async throws {
        let root = directory()
        let personal = try Client(port: 12345, account: "a1", grant: "move")
        let studio = try Client(port: 12345, account: "a2", grant: "move")
        let source = try MailSync(root: root, client: personal)
        let original = Draft(source: nil, identity: .reader, content: Content(body: "未发送"))
        try source.saveDrafts([original])
        var box = Mailbox()
        box.restore(source.cache.drafts)
        box.active = original
        var moved = original
        moved.identity = .studio
        let failed = try MailSync(root: root, client: studio, save: { _ in throw SyncError.disk })
        var stores: [Account: MailSync] = [.personal: source, .studio: failed]
        XCTAssertThrowsError(try box.update(moved, stores: stores))
        XCTAssertEqual(box.drafts, [original])
        XCTAssertTrue(box.persistDrafts(to: stores).isEmpty)
        XCTAssertEqual(try MailSync(root: root, client: personal).cache.drafts, [original])
        XCTAssertTrue(try MailSync(root: root, client: studio).cache.drafts.isEmpty)

        let target = try MailSync(root: root, client: studio)
        stores[.studio] = target
        try box.update(moved, stores: stores)
        let saved = try XCTUnwrap(box.drafts.first)
        XCTAssertEqual(saved.identity, .studio)
        XCTAssertEqual(saved.version, original.version + 1)
        XCTAssertEqual(try MailSync(root: root, client: studio).cache.drafts, [saved])
        XCTAssertEqual(try MailSync(root: root, client: personal).cache.drafts, [original])
        // Simulate termination after the target commit, before source cleanup.
        for pair in [[source, target], [target, source]] {
            var restored = Mailbox()
            for store in pair { restored.restore(store.cache.drafts) }
            XCTAssertEqual(restored.drafts, [saved])
        }
        XCTAssertTrue(box.persistDrafts(to: stores).isEmpty)
        XCTAssertTrue(try MailSync(root: root, client: personal).cache.drafts.isEmpty)
        XCTAssertEqual(try MailSync(root: root, client: studio).cache.drafts, [saved])
    }
}

extension SyncTests {
    @MainActor
    func testExpiredOfflineLeaseRestoresOnlyAfterReadCheck() async throws {
        let root = directory()
        let client = try Client(port: port(), account: "a1", grant: "lease")
        let file = try CacheFile(root: root, client: client)
        var state = Cache()
        state.expires = .distantPast
        state.drafts = [Draft(source: nil, identity: .reader, content: Content(body: "续期"))]
        state.pending = [Mutation(id: "m1", flag: .read, target: true, version: 1)]
        try file.save(state)
        let offline = try MailSync(root: root, client: client)
        XCTAssertTrue(offline.needsVerification && offline.cache.pending.isEmpty)
        let restart = try MailSync(root: root, client: client)
        XCTAssertTrue(restart.needsVerification && restart.cache.drafts.isEmpty)
        try await restart.synchronize()
        XCTAssertFalse(restart.needsVerification)
        XCTAssertEqual(restart.cache.drafts, state.drafts)
        XCTAssertTrue(restart.cache.pending.isEmpty)
        XCTAssertEqual(restart.cache.letters["m1"]?.read, true)
    }

    @MainActor
    func testUnknownRefreshNeverReplaysOrReopensOldGrant() async throws {
        // 400 invalid_grant, ambiguous 503, changed device, second 401.
        for (device, character) in [("inactive", "w"), ("timeout", "x"), ("wrong", "y"), ("twice", "z")] {
            let root = directory()
            let tokens = Client.Tokens(device_id: device, access_token: String(repeating: "a", count: 43),
                                       refresh_token: String(repeating: character, count: 43),
                                       token_type: "Bearer", expires_in: 900, scope: "mail.read mail.modify")
            let client = try Client(port: port(), account: "a1", pilot: tokens)
            let file = try CacheFile(root: root, client: client)
            var state = Cache()
            state.drafts = [Draft(source: nil, identity: .reader, content: Content(body: "本机草稿"))]
            state.pending = [Mutation(id: "m1", flag: .read, target: true, version: 1)]
            state.cursor = "c3"
            try file.save(state)
            let sync = try MailSync(root: root, client: client)
            do {
                try await sync.synchronize()
                XCTFail("Expected locked grant")
            } catch let error as SyncError {
                let expected: [String: SyncError] = ["inactive": .http(400), "timeout": .http(503),
                                                     "wrong": .invalid, "twice": .locked]
                XCTAssertEqual(error, expected[device])
            }
            XCTAssertTrue(sync.requiresAuthorization)
            XCTAssertEqual(try file.accessState(), .reauthorize)
            let offline = try MailSync(root: root, client: client)
            XCTAssertTrue(offline.needsVerification && offline.requiresAuthorization)
            XCTAssertTrue(offline.cache.drafts.isEmpty && offline.cache.pending.isEmpty)
            XCTAssertThrowsError(try offline.saveDrafts([]))
            do { try await offline.synchronize(); XCTFail("Must not repeat refresh") }
            catch SyncError.locked {}
            let saved = try file.load()
            XCTAssertEqual(saved.drafts, state.drafts)
            XCTAssertEqual(saved.pending.first?.key, state.pending.first?.key)
            XCTAssertEqual(saved.cursor, state.cursor)

            let other = Client.Tokens(device_id: "other", access_token: String(repeating: "b", count: 43),
                                      refresh_token: String(repeating: "c", count: 43),
                                      token_type: "Bearer", expires_in: 900, scope: "mail.read mail.modify")
            let fresh = try Client(port: client.port, account: "a1", pilot: other)
            let isolated = try MailSync(root: root, client: fresh)
            XCTAssertTrue(isolated.cache.drafts.isEmpty && isolated.cache.pending.isEmpty)
            XCTAssertNil(isolated.cache.cursor)
        }
    }
}
