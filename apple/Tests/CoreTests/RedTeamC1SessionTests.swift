import Foundation
import XCTest

private actor StubHTTPTransport: HTTPTransport {
    typealias Handler = @Sendable (URLRequest) async throws -> (Data, HTTPURLResponse)
    private var handler: Handler
    private(set) var recordedRequests: [URLRequest] = []

    init(handler: @escaping Handler) {
        self.handler = handler
    }

    func setHandler(_ next: @escaping Handler) {
        handler = next
    }

    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        recordedRequests.append(request)
        let current = handler
        return try await current(request)
    }
}

private func makeHTTPResponse(url: URL, status: Int, headers: [String: String] = [:]) -> HTTPURLResponse {
    HTTPURLResponse(url: url, statusCode: status, httpVersion: "HTTP/1.1", headerFields: headers)!
}

private func makeLoginJSON(
    username: String,
    sessionId: String,
    token: String,
    expiresAt: String = "2027-02-01T00:00:00Z",
    absoluteExpiresAt: String = "2027-04-01T00:00:00Z"
) -> Data {
    let payload: [String: Any] = [
        "authenticated": true,
        "username": username,
        "user": ["id": username, "username": username],
        "session_id": sessionId,
        "session_kind": "native",
        "platform": "macos",
        "device_label": "Unit Test Mac",
        "expires_at": expiresAt,
        "absolute_expires_at": absoluteExpiresAt,
        "reauth_expires_at": NSNull(),
        "totp_enabled": false,
        "recovery_code_used": false,
        "remaining_recovery_codes": 0,
        "token": token
    ]
    return try! JSONSerialization.data(withJSONObject: payload)
}

private func makeNavJSON(accountId: String, sensitivity: String = "personal") -> Data {
    let payload: [String: Any] = [
        "unified": ["inbox": 1, "inbox_unread": 1, "starred": 0, "sent": 0, "all": 1],
        "folders": [],
        "accounts": [
            [
                "id": accountId,
                "name": "Account \(accountId)",
                "email": "\(accountId)@example.org",
                "unread_count": 1,
                "sensitivity": sensitivity
            ]
        ]
    ]
    return try! JSONSerialization.data(withJSONObject: payload)
}

private func makeMessagesJSON(id: String, accountId: String, subject: String, snippet: String, sensitivity: String = "personal") -> Data {
    let payload: [String: Any] = [
        "items": [
            [
                "id": id,
                "account_id": accountId,
                "account_name": "Account \(accountId)",
                "account_sensitivity": sensitivity,
                "from_text": "sender@example.org",
                "to_text": "me@example.org",
                "subject": subject,
                "snippet": snippet,
                "date_utc": "2026-12-30T01:00:00Z",
                "is_sent": false,
                "is_read": false,
                "is_starred": false,
                "state": "ARCHIVED_LOCAL",
                "inbox_active": true,
                "has_attachments": false,
                "attachment_count": 0,
                "folders": []
            ]
        ],
        "total": 1,
        "limit": 40,
        "offset": 0
    ]
    return try! JSONSerialization.data(withJSONObject: payload)
}

@MainActor
final class RedTeamC1SessionTests: XCTestCase {
    private var tempDir: URL!

    override func setUp() async throws {
        tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("lr-tests-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
    }

    override func tearDown() async throws {
        if let tempDir {
            try? FileManager.default.removeItem(at: tempDir)
        }
    }

    private func makePreferences() -> AppPreferences {
        let suite = "org.example.letterroost.test.\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        return AppPreferences(defaults: defaults)
    }

    // MARK: - C1 Scenario 1: `401 totp_required` & `totp_invalid` NEVER clear session or cache

    func test401TOTPRequiredDoesNotLogoutOrClearCache() async throws {
        let token = "lr_app_" + String(repeating: "a", count: 43)
        let site = try SiteURL("https://mail.example.org")
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!

        let initialRecord = NativeSessionRecord(
            site: site,
            token: token,
            sessionId: "ses_existing",
            subjectId: "alice",
            username: "alice",
            platform: "macos",
            deviceLabel: "Mac",
            expiresAt: fixedNow.addingTimeInterval(30 * 86_400),
            absoluteExpiresAt: fixedNow.addingTimeInterval(90 * 86_400),
            lastRotatedAt: fixedNow,
            totpEnabled: true,
            remainingRecoveryCodes: 8,
            reauthExpiresAt: nil
        )
        let keychain = InMemoryKeychainStore(initial: initialRecord)
        let cache = MailCacheStore(baseDirectory: tempDir)
        let contacts = LocalContactIndex(baseDirectory: tempDir)
        let ql = QuickLookTempStore(temporaryDirectory: tempDir)

        let transport = StubHTTPTransport { req in
            let body = try JSONSerialization.data(withJSONObject: [
                "code": "totp_required",
                "error": "totp_required",
                "message": "totp code is required",
                "totp_required": true
            ])
            return (body, makeHTTPResponse(url: req.url!, status: 401))
        }

        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: keychain,
            cacheStore: cache,
            contactIndex: contacts,
            quickLookStore: ql,
            preferences: makePreferences(),
            clock: { fixedNow }
        )

        let scope = try XCTUnwrap(coordinator.currentScope)
        await cache.saveNavigation(MailNavigation(accounts: [], folders: [], unified: ["inbox": 3]), scope: scope, now: fixedNow)

        do {
            _ = try await coordinator.login(address: "https://mail.example.org", username: "alice", password: "secret")
            XCTFail("Expected totpRequired error")
        } catch let err as APIError {
            XCTAssertEqual(err, .totpRequired(message: "totp code is required"))
            XCTAssertFalse(err.isTerminalSessionExpiry)
        }

        // Session and cache remain completely intact!
        XCTAssertTrue(coordinator.isAuthenticated)
        XCTAssertEqual(coordinator.session?.sessionId, "ses_existing")
        let cachedNav = await cache.loadNavigation(scope: scope)
        XCTAssertEqual(cachedNav?.unified["inbox"], 3)
    }

    // MARK: - C1 Scenario 2: Late `401 session_expired` from old `sessionGen` MUST NOT log out new session

    func testLate401FromOldGenerationDoesNotLogoutNewAccount() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let tokenA = "lr_app_" + String(repeating: "A", count: 43)
        let tokenB = "lr_app_" + String(repeating: "B", count: 43)

        let gate = AsyncGate()

        let transport = StubHTTPTransport { req in
            let path = req.url?.path ?? ""
            if path.hasSuffix("/api/mobile/auth/login") {
                let bodyObj = (try? JSONSerialization.jsonObject(with: req.httpBody ?? Data()) as? [String: String]) ?? [:]
                let user = bodyObj["username"] ?? "alice"
                let data = makeLoginJSON(
                    username: user,
                    sessionId: user == "alice" ? "ses_alice" : "ses_bob",
                    token: user == "alice" ? tokenA : tokenB
                )
                return (data, makeHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/api/slow-endpoint") {
                await gate.wait()
                let errBody = try JSONSerialization.data(withJSONObject: [
                    "code": "session_expired",
                    "error": "session_expired",
                    "message": "unauthorized"
                ])
                return (errBody, makeHTTPResponse(url: req.url!, status: 401))
            }
            return (Data("{}".utf8), makeHTTPResponse(url: req.url!, status: 200))
        }

        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: InMemoryKeychainStore(),
            cacheStore: MailCacheStore(baseDirectory: tempDir),
            contactIndex: LocalContactIndex(baseDirectory: tempDir),
            quickLookStore: QuickLookTempStore(temporaryDirectory: tempDir),
            preferences: makePreferences(),
            clock: { fixedNow }
        )

        // Login as Alice (sessionGen = 1)
        _ = try await coordinator.login(address: "https://mail.example.org", username: "alice", password: "pw")
        let genA = coordinator.sessionGen

        // Start a slow request under Alice's session
        let staleTask = Task { () -> APIError? in
            do {
                _ = try await coordinator.request("/api/slow-endpoint")
                return nil
            } catch let err as APIError {
                return err
            } catch {
                return nil
            }
        }

        // Wait briefly so staleTask captures Alice's scope and blocks on gate
        try await Task.sleep(for: .milliseconds(40))

        // Switch to Bob (sessionGen = 2)
        _ = try await coordinator.login(address: "https://mail.example.org", username: "bob", password: "pw")
        XCTAssertGreaterThan(coordinator.sessionGen, genA)
        XCTAssertEqual(coordinator.session?.subjectId, "bob")

        // Now release Alice's late 401 session_expired response
        await gate.open()
        let staleError = await staleTask.value
        XCTAssertEqual(staleError, .cancelled)

        // Bob's session MUST still be authenticated and untouched!
        XCTAssertTrue(coordinator.isAuthenticated)
        XCTAssertEqual(coordinator.session?.subjectId, "bob")
        XCTAssertEqual(coordinator.session?.token, tokenB)
    }

    // MARK: - C1 Scenario 3: Late `200 OK` from old `sessionGen` MUST NOT overwrite new account's memory or disk cache

    func testLateSuccessResponseFromOldGenerationNeverOverwritesNewAccount() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let tokenA = "lr_app_" + String(repeating: "A", count: 43)
        let tokenB = "lr_app_" + String(repeating: "B", count: 43)
        let aliceMessagesGate = AsyncGate()

        let transport = StubHTTPTransport { req in
            let path = req.url?.path ?? ""
            let auth = req.value(forHTTPHeaderField: "Authorization") ?? ""
            if path.hasSuffix("/api/mobile/auth/login") {
                let bodyObj = (try? JSONSerialization.jsonObject(with: req.httpBody ?? Data()) as? [String: String]) ?? [:]
                let user = bodyObj["username"] ?? "alice"
                let data = makeLoginJSON(
                    username: user,
                    sessionId: user == "alice" ? "ses_alice" : "ses_bob",
                    token: user == "alice" ? tokenA : tokenB
                )
                return (data, makeHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/api/nav/tree") {
                let acc = auth.contains(tokenA) ? "acc_alice" : "acc_bob"
                return (makeNavJSON(accountId: acc), makeHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/api/messages") {
                if auth.contains(tokenA) {
                    await aliceMessagesGate.wait()
                    return (
                        makeMessagesJSON(id: "msg_alice", accountId: "acc_alice", subject: "Alice Secret", snippet: "Alice body"),
                        makeHTTPResponse(url: req.url!, status: 200)
                    )
                } else {
                    return (
                        makeMessagesJSON(id: "msg_bob", accountId: "acc_bob", subject: "Bob Inbox", snippet: "Bob body"),
                        makeHTTPResponse(url: req.url!, status: 200)
                    )
                }
            }
            return (Data("{}".utf8), makeHTTPResponse(url: req.url!, status: 200))
        }

        let cache = MailCacheStore(baseDirectory: tempDir)
        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: InMemoryKeychainStore(),
            cacheStore: cache,
            contactIndex: LocalContactIndex(baseDirectory: tempDir),
            quickLookStore: QuickLookTempStore(temporaryDirectory: tempDir),
            preferences: makePreferences(),
            clock: { fixedNow }
        )
        let store = MailStore(session: coordinator)

        // Login as Alice and start loading inbox (will stall on /api/messages)
        _ = try await coordinator.login(address: "https://mail.example.org", username: "alice", password: "pw")
        let aliceScope = try XCTUnwrap(coordinator.currentScope)
        let aliceRefresh = Task { await store.refresh() }
        try await Task.sleep(for: .milliseconds(50))

        // Switch to Bob and complete Bob's inbox refresh
        _ = try await coordinator.login(address: "https://mail.example.org", username: "bob", password: "pw")
        let bobScope = try XCTUnwrap(coordinator.currentScope)
        await store.refresh()
        XCTAssertEqual(store.rows.map(\.id), ["msg_bob"])

        // Now allow Alice's late 200 OK response to arrive
        await aliceMessagesGate.open()
        await aliceRefresh.value

        // Memory AND Bob's disk cache MUST still contain ONLY Bob's mail!
        XCTAssertEqual(store.rows.map(\.id), ["msg_bob"])
        let bobCached = await cache.loadBucket(filter: MailFilter(), scope: bobScope, now: fixedNow)
        XCTAssertEqual(bobCached?.rows.map(\.id), ["msg_bob"])

        // Alice's late response also must not have been written to Alice's bucket after session switch
        let aliceCached = await cache.loadBucket(filter: MailFilter(), scope: aliceScope, now: fixedNow)
        XCTAssertNil(aliceCached)
    }

    // MARK: - C1 Scenarios 4 & 5: Account/Host isolation & Restart non-leakage

    func testCacheIsolationAcrossAccountsHostsAndRestarts() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let cache = MailCacheStore(baseDirectory: tempDir)
        let filter = MailFilter()

        let scopeAliceHost1 = SessionScope(origin: "https://a.example.org", subjectId: "alice", sessionId: "ses_1", sessionGen: 1)
        let scopeBobHost1 = SessionScope(origin: "https://a.example.org", subjectId: "bob", sessionId: "ses_2", sessionGen: 2)
        let scopeAliceHost2 = SessionScope(origin: "https://b.example.org", subjectId: "alice", sessionId: "ses_3", sessionGen: 3)
        let scopeAliceNewSession = SessionScope(origin: "https://a.example.org", subjectId: "alice", sessionId: "ses_4_relogin", sessionGen: 4)

        let aliceRow = MailItem(id: "m_alice", accountId: "acc1", accountSensitivity: "personal", subject: "Alice", snippet: "hello")
        await cache.saveBucket(filter: filter, rows: [aliceRow], total: 1, workAccountIDs: [], scope: scopeAliceHost1, now: fixedNow)

        // Same origin + subject + sessionId (cold restart of same valid session) -> hits cache
        let sameSessionHit = await cache.loadBucket(filter: filter, scope: scopeAliceHost1, now: fixedNow)
        XCTAssertEqual(sameSessionHit?.rows.map(\.id), ["m_alice"])

        // Different subject on same host -> MISS (isolated)
        let bobHit = await cache.loadBucket(filter: filter, scope: scopeBobHost1, now: fixedNow)
        XCTAssertNil(bobHit)

        // Same subject on different host -> MISS (isolated)
        let host2Hit = await cache.loadBucket(filter: filter, scope: scopeAliceHost2, now: fixedNow)
        XCTAssertNil(host2Hit)

        // Same subject + host after re-login with new sessionId (even if old file survived crash) -> MISS (sessionId bound!)
        let reloginHit = await cache.loadBucket(filter: filter, scope: scopeAliceNewSession, now: fixedNow)
        XCTAssertNil(reloginHit)
    }

    // MARK: - 403 `reauth_required` pauses & replays sensitive action without logging out

    func test403ReauthRequiredPausesAndReplaysWithoutLogout() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let token = "lr_app_" + String(repeating: "R", count: 43)
        let state = ReauthCounter()

        let transport = StubHTTPTransport { req in
            let path = req.url?.path ?? ""
            if path.hasSuffix("/api/mobile/auth/login") {
                return (makeLoginJSON(username: "alice", sessionId: "ses_1", token: token), makeHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/api/auth/reauth") {
                await state.markReauthed()
                let body = try JSONSerialization.data(withJSONObject: [
                    "reauthed": true,
                    "reauth_window_seconds": 600,
                    "reauth_expires_at": "2026-12-30T02:10:00Z"
                ])
                return (body, makeHTTPResponse(url: req.url!, status: 200))
            }
            if path.contains("/api/auth/sessions/ses_other") {
                let authed = await state.isReauthed()
                if !authed {
                    let body = try JSONSerialization.data(withJSONObject: [
                        "code": "reauth_required",
                        "error": "reauth_required",
                        "message": "password verification required",
                        "details": ["reauth_window_seconds": 600]
                    ])
                    return (body, makeHTTPResponse(url: req.url!, status: 403))
                }
                return (Data("{\"revoked\":true}".utf8), makeHTTPResponse(url: req.url!, status: 200))
            }
            return (Data("{}".utf8), makeHTTPResponse(url: req.url!, status: 200))
        }

        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: InMemoryKeychainStore(),
            cacheStore: MailCacheStore(baseDirectory: tempDir),
            contactIndex: LocalContactIndex(baseDirectory: tempDir),
            quickLookStore: QuickLookTempStore(temporaryDirectory: tempDir),
            preferences: makePreferences(),
            clock: { fixedNow }
        )

        _ = try await coordinator.login(address: "https://mail.example.org", username: "alice", password: "pw")

        var reauthPromptCount = 0
        coordinator.customReauthPrompter = { _ in
            reauthPromptCount += 1
            // Verify session was NOT cleared when 403 reauth_required occurred!
            XCTAssertTrue(coordinator.isAuthenticated)
            _ = try? await coordinator.reauthenticate(password: "pw")
            return true
        }

        try await coordinator.revokeSession(id: "ses_other", isCurrent: false)
        XCTAssertEqual(reauthPromptCount, 1)
        XCTAssertTrue(coordinator.isAuthenticated)
        XCTAssertNotNil(coordinator.session?.reauthExpiresAt)
    }

    // MARK: - 7-day silent rotation enforces 90-day absolute cap

    func testSilentRotationRespects90DayAbsoluteCap() async throws {
        let day0 = RFC3339Date.parse("2026-12-01T00:00:00Z")!
        let day85 = day0.addingTimeInterval(85 * 86_400)
        let day90 = day0.addingTimeInterval(90 * 86_400)
        let token1 = "lr_app_" + String(repeating: "1", count: 43)
        let token2 = "lr_app_" + String(repeating: "2", count: 43)

        let site = try SiteURL("https://mail.example.org")
        let initial = NativeSessionRecord(
            site: site,
            token: token1,
            sessionId: "ses_90",
            subjectId: "alice",
            username: "alice",
            platform: "ios",
            deviceLabel: "iPhone",
            expiresAt: day0.addingTimeInterval(88 * 86_400),
            absoluteExpiresAt: day90,
            lastRotatedAt: day0.addingTimeInterval(70 * 86_400), // 15 days ago -> needs rotation
            totpEnabled: false,
            remainingRecoveryCodes: 0,
            reauthExpiresAt: nil
        )

        // Even if server returned a date beyond day90, client clamps to absoluteExpiresAt!
        let beyondCap = RFC3339Date.format(day0.addingTimeInterval(115 * 86_400))
        let transport = StubHTTPTransport { req in
            let data = makeLoginJSON(
                username: "alice",
                sessionId: "ses_90",
                token: token2,
                expiresAt: beyondCap,
                absoluteExpiresAt: RFC3339Date.format(day90)
            )
            return (data, makeHTTPResponse(url: req.url!, status: 200))
        }

        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: InMemoryKeychainStore(initial: initial),
            cacheStore: MailCacheStore(baseDirectory: tempDir),
            contactIndex: LocalContactIndex(baseDirectory: tempDir),
            quickLookStore: QuickLookTempStore(temporaryDirectory: tempDir),
            preferences: makePreferences(),
            clock: { day85 }
        )

        await coordinator.refreshTokenIfNeeded()
        XCTAssertEqual(coordinator.session?.token, token2)
        XCTAssertEqual(coordinator.session?.expiresAt, day90)
        XCTAssertEqual(coordinator.session?.absoluteExpiresAt, day90)
    }

    // MARK: - Network error preserves active session and read-only cache

    func testNetworkErrorPreservesSessionAndCache() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let token = "lr_app_" + String(repeating: "N", count: 43)
        let site = try SiteURL("https://mail.example.org")
        let initial = NativeSessionRecord(
            site: site,
            token: token,
            sessionId: "ses_net",
            subjectId: "alice",
            username: "alice",
            platform: "ios",
            deviceLabel: "iPhone",
            expiresAt: fixedNow.addingTimeInterval(30 * 86_400),
            absoluteExpiresAt: fixedNow.addingTimeInterval(90 * 86_400),
            lastRotatedAt: fixedNow,
            totpEnabled: false,
            remainingRecoveryCodes: 0,
            reauthExpiresAt: nil
        )
        let cache = MailCacheStore(baseDirectory: tempDir)
        let transport = StubHTTPTransport { _ in
            throw APIError.networkFailure(message: "offline")
        }

        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: InMemoryKeychainStore(initial: initial),
            cacheStore: cache,
            contactIndex: LocalContactIndex(baseDirectory: tempDir),
            quickLookStore: QuickLookTempStore(temporaryDirectory: tempDir),
            preferences: makePreferences(),
            clock: { fixedNow }
        )
        let scope = try XCTUnwrap(coordinator.currentScope)
        let cachedItem = MailItem(id: "m1", accountId: "a1", accountSensitivity: "personal", subject: "Cached", snippet: "ok")
        await cache.saveBucket(filter: MailFilter(), rows: [cachedItem], total: 1, workAccountIDs: [], scope: scope, now: fixedNow)

        let store = MailStore(session: coordinator)
        await store.bootstrap()

        // Session stays alive, cached row stays readable, error goes to non-blocking banner!
        XCTAssertTrue(coordinator.isAuthenticated)
        XCTAssertEqual(store.rows.map(\.id), ["m1"])
        XCTAssertNotNil(store.refreshBannerError)
    }

    // MARK: - Batch Flags Partial-Failure Rollback

    func testBatchFlagsPartialFailureRollsBackOnlyFailedIDs() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let token = "lr_app_" + String(repeating: "F", count: 43)
        let site = try SiteURL("https://mail.example.org")
        let initial = NativeSessionRecord(
            site: site,
            token: token,
            sessionId: "ses_flags",
            subjectId: "alice",
            username: "alice",
            platform: "macos",
            deviceLabel: "Mac",
            expiresAt: fixedNow.addingTimeInterval(30 * 86_400),
            absoluteExpiresAt: fixedNow.addingTimeInterval(90 * 86_400),
            lastRotatedAt: fixedNow,
            totpEnabled: false,
            remainingRecoveryCodes: 0,
            reauthExpiresAt: nil
        )

        let transport = StubHTTPTransport { req in
            let path = req.url?.path ?? ""
            if path.hasSuffix("/api/nav/tree") {
                return (makeNavJSON(accountId: "a1"), makeHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/api/messages") {
                let payload: [String: Any] = [
                    "items": [
                        [
                            "id": "m1", "account_id": "a1", "account_name": "Personal", "account_sensitivity": "personal",
                            "from_text": "a@example.org", "to_text": "me@example.org", "subject": "One", "snippet": "S1",
                            "date_utc": "2026-12-30T01:00:00Z", "is_sent": false, "is_read": false, "is_starred": false,
                            "state": "ARCHIVED_LOCAL", "inbox_active": true, "has_attachments": false, "attachment_count": 0, "folders": []
                        ],
                        [
                            "id": "m2", "account_id": "a1", "account_name": "Personal", "account_sensitivity": "personal",
                            "from_text": "b@example.org", "to_text": "me@example.org", "subject": "Two", "snippet": "S2",
                            "date_utc": "2026-12-30T00:30:00Z", "is_sent": false, "is_read": false, "is_starred": false,
                            "state": "ARCHIVED_LOCAL", "inbox_active": true, "has_attachments": false, "attachment_count": 0, "folders": []
                        ]
                    ],
                    "total": 2, "limit": 40, "offset": 0
                ]
                return (try JSONSerialization.data(withJSONObject: payload), makeHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/api/messages/batch-flags") {
                let res: [String: Any] = [
                    "updated": ["m1"],
                    "failed": [["id": "m2", "error": "message not found"]]
                ]
                return (try JSONSerialization.data(withJSONObject: res), makeHTTPResponse(url: req.url!, status: 200))
            }
            return (Data("{}".utf8), makeHTTPResponse(url: req.url!, status: 200))
        }

        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: InMemoryKeychainStore(initial: initial),
            cacheStore: MailCacheStore(baseDirectory: tempDir),
            contactIndex: LocalContactIndex(baseDirectory: tempDir),
            quickLookStore: QuickLookTempStore(temporaryDirectory: tempDir),
            preferences: makePreferences(),
            clock: { fixedNow }
        )
        let store = MailStore(session: coordinator)
        await store.refresh()
        XCTAssertEqual(store.rows.count, 2)

        let summary = try await store.batchSetFlags(ids: ["m1", "m2"], isRead: true)
        XCTAssertEqual(summary.succeededCount, 1)
        XCTAssertEqual(summary.failedCount, 1)
        let byID = Dictionary(uniqueKeysWithValues: store.rows.map { ($0.id, $0) })
        XCTAssertEqual(byID["m1"]?.isRead, true)
        // m2 failed -> rolled back to unread!
        XCTAssertEqual(byID["m2"]?.isRead, false)
    }

    // MARK: - Current-Gen `401 session_expired` Atomic Cleanup & Wrong Reauth Password Non-Logout

    func testCurrentGen401SessionExpiredAtomicallyWipesKeychainCacheContactsAndQuickLook() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let token = "lr_app_" + String(repeating: "X", count: 43)
        let site = try SiteURL("https://mail.example.org")
        let initial = NativeSessionRecord(
            site: site,
            token: token,
            sessionId: "ses_expire",
            subjectId: "alice",
            username: "alice",
            platform: "ios",
            deviceLabel: "iPhone",
            expiresAt: fixedNow.addingTimeInterval(30 * 86_400),
            absoluteExpiresAt: fixedNow.addingTimeInterval(90 * 86_400),
            lastRotatedAt: fixedNow,
            totpEnabled: true,
            remainingRecoveryCodes: 8,
            reauthExpiresAt: nil
        )
        let keychain = InMemoryKeychainStore(initial: initial)
        let cache = MailCacheStore(baseDirectory: tempDir)
        let contacts = LocalContactIndex(baseDirectory: tempDir)
        let ql = QuickLookTempStore(temporaryDirectory: tempDir)

        let transport = StubHTTPTransport { req in
            let path = req.url?.path ?? ""
            if path.hasSuffix("/api/auth/reauth") {
                let body = try JSONSerialization.data(withJSONObject: [
                    "code": "invalid_credentials",
                    "error": "invalid_credentials",
                    "message": "invalid username or password"
                ])
                return (body, makeHTTPResponse(url: req.url!, status: 401))
            }
            let body = try JSONSerialization.data(withJSONObject: [
                "code": "session_expired",
                "error": "session_expired",
                "message": "unauthorized",
                "details": ["reason": "revoked"]
            ])
            return (body, makeHTTPResponse(url: req.url!, status: 401))
        }

        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: keychain,
            cacheStore: cache,
            contactIndex: contacts,
            quickLookStore: ql,
            preferences: makePreferences(),
            clock: { fixedNow }
        )
        let scope = try XCTUnwrap(coordinator.currentScope)
        await cache.saveNavigation(MailNavigation(accounts: [], folders: [], unified: ["inbox": 2]), scope: scope, now: fixedNow)
        _ = await contacts.ingest(addresses: [MailAddress(address: "friend@example.org", name: "Friend")], scope: scope, now: fixedNow)
        let qlFile = try ql.writeAttachment(viewerSessionID: "v1", attachmentID: "a1", filename: "doc.pdf", data: Data("PDF".utf8))
        XCTAssertTrue(FileManager.default.fileExists(atPath: qlFile.path))

        // 1. Wrong password on /api/auth/reauth returns 401 invalid_credentials -> MUST NOT log out!
        do {
            _ = try await coordinator.reauthenticate(password: "wrong")
            XCTFail("Expected invalidCredentials")
        } catch let err as APIError {
            XCTAssertEqual(err, .invalidCredentials(message: "invalid username or password"))
        }
        XCTAssertTrue(coordinator.isAuthenticated)
        XCTAssertNotNil(keychain.load(now: fixedNow))

        // 2. Current-gen 401 session_expired -> MUST log out & atomically wipe everything!
        do {
            _ = try await coordinator.request("/api/nav/tree")
            XCTFail("Expected sessionExpired")
        } catch let err as APIError {
            XCTAssertTrue(err.isTerminalSessionExpiry)
        }
        XCTAssertFalse(coordinator.isAuthenticated)
        XCTAssertNil(keychain.load(now: fixedNow))
        let navAfter = await cache.loadNavigation(scope: scope)
        XCTAssertNil(navAfter)
        let contactsAfter = await contacts.count(scope: scope)
        XCTAssertEqual(contactsAfter, 0)
        XCTAssertFalse(FileManager.default.fileExists(atPath: ql.rootURL.path))
    }
}

private actor AsyncGate {
    private var isOpen = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    func wait() async {
        if isOpen { return }
        await withCheckedContinuation { continuation in
            waiters.append(continuation)
        }
    }

    func open() {
        isOpen = true
        let list = waiters
        waiters.removeAll()
        for w in list { w.resume() }
    }
}

private actor ReauthCounter {
    private var reauthed = false
    func markReauthed() { reauthed = true }
    func isReauthed() -> Bool { reauthed }
}
