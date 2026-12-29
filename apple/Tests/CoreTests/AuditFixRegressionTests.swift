import Foundation
import XCTest

private actor RegressionHTTPTransport: HTTPTransport {
    typealias Handler = @Sendable (URLRequest) async throws -> (Data, HTTPURLResponse)
    private var handler: Handler
    private(set) var requests: [URLRequest] = []

    init(handler: @escaping Handler) {
        self.handler = handler
    }

    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        requests.append(request)
        let current = handler
        return try await current(request)
    }

    func recordedRequests() -> [URLRequest] {
        requests
    }
}

private actor RegressionGate {
    private var opened = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    func wait() async {
        if opened { return }
        await withCheckedContinuation { continuation in
            waiters.append(continuation)
        }
    }

    func open() {
        opened = true
        let list = waiters
        waiters.removeAll()
        for waiter in list { waiter.resume() }
    }
}

private func regHTTPResponse(url: URL, status: Int) -> HTTPURLResponse {
    HTTPURLResponse(url: url, statusCode: status, httpVersion: "HTTP/1.1", headerFields: nil)!
}

private func regLoginPayload(username: String, sessionId: String, token: String) -> Data {
    let payload: [String: Any] = [
        "authenticated": true,
        "username": username,
        "user": ["id": username, "username": username],
        "session_id": sessionId,
        "session_kind": "native",
        "platform": "macos",
        "device_label": "Regression Mac",
        "expires_at": "2027-02-01T00:00:00Z",
        "absolute_expires_at": "2027-04-01T00:00:00Z",
        "reauth_expires_at": NSNull(),
        "totp_enabled": false,
        "recovery_code_used": false,
        "remaining_recovery_codes": 0,
        "token": token
    ]
    return try! JSONSerialization.data(withJSONObject: payload)
}

@MainActor
final class AuditFixRegressionTests: XCTestCase {
    private var tempDir: URL!

    override func setUp() async throws {
        tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("lr-regression-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
    }

    override func tearDown() async throws {
        if let tempDir {
            try? FileManager.default.removeItem(at: tempDir)
        }
    }

    private func makePreferences() -> AppPreferences {
        AppPreferences(defaults: UserDefaults(suiteName: "org.example.letterroost.reg.\(UUID().uuidString)")!)
    }

    // MARK: - P0: Cross-Server Attachment Upload Leak Blocked & Cancelled on Session Switch

    func testP0CrossServerAttachmentUploadBlockedAndCancelledOnSwitch() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let tokenA = "lr_app_" + String(repeating: "a", count: 43)
        let tokenB = "lr_app_" + String(repeating: "b", count: 43)

        let transport = RegressionHTTPTransport { req in
            let host = req.url?.host ?? ""
            let path = req.url?.path ?? ""
            if path.hasSuffix("/api/mobile/auth/login") {
                if host == "server-a.example.org" {
                    return (regLoginPayload(username: "alice", sessionId: "ses_a", token: tokenA), regHTTPResponse(url: req.url!, status: 200))
                } else {
                    return (regLoginPayload(username: "bob", sessionId: "ses_b", token: tokenB), regHTTPResponse(url: req.url!, status: 200))
                }
            }
            return (Data("{}".utf8), regHTTPResponse(url: req.url!, status: 200))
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

        // Login to Server A and capture composer's bound scope
        _ = try await coordinator.login(address: "https://server-a.example.org", username: "alice", password: "pw")
        let scopeA = try XCTUnwrap(coordinator.currentScope)

        let fileReadGate = RegressionGate()
        let uploadTask = Task<APIError?, Never> {
            // Simulate detached file read registered with coordinator
            let readTask = Task.detached {
                await fileReadGate.wait()
                try Task.checkCancellation()
                return Data("SECRET_ATTACHMENT_FROM_SERVER_A".utf8)
            }
            let cancelID = await MainActor.run { coordinator.registerCancellableTask { readTask.cancel() } }
            do {
                let bytes = try await readTask.value
                await MainActor.run { coordinator.unregisterCancellableTask(cancelID) }
                _ = try await coordinator.request(
                    "/api/drafts/draft_a/attachments",
                    method: "POST",
                    body: bytes,
                    contentType: "multipart/form-data; boundary=test",
                    expectedScope: scopeA
                )
                return nil
            } catch let apiError as APIError {
                await MainActor.run { coordinator.unregisterCancellableTask(cancelID) }
                return apiError
            } catch is CancellationError {
                await MainActor.run { coordinator.unregisterCancellableTask(cancelID) }
                return .cancelled
            } catch {
                await MainActor.run { coordinator.unregisterCancellableTask(cancelID) }
                return nil
            }
        }

        try await Task.sleep(for: .milliseconds(40))

        // Logout from Server A & login to Server B while attachment read is in flight
        await coordinator.logout()
        _ = try await coordinator.login(address: "https://server-b.example.org", username: "bob", password: "pw")

        await fileReadGate.open()
        let uploadResult = await uploadTask.value
        XCTAssertEqual(uploadResult, .cancelled)

        // Also directly test calling `request(..., expectedScope: scopeA)` after switching to Server B
        do {
            _ = try await coordinator.request(
                "/api/drafts/draft_a/attachments",
                method: "POST",
                body: Data("SECRET".utf8),
                expectedScope: scopeA
            )
            XCTFail("Expected cancelled error when expectedScope does not match current Server B session")
        } catch let err as APIError {
            XCTAssertEqual(err, .cancelled)
        }

        // Verify Server B NEVER received any attachment POST!
        let allRequests = await transport.recordedRequests()
        let leaked = allRequests.filter { $0.url?.host == "server-b.example.org" && ($0.url?.path.contains("/attachments") == true) }
        XCTAssertTrue(leaked.isEmpty, "Attachment MUST NOT leak to Server B")
    }

    // MARK: - P1-1: Concurrent Logins Monotonic Sequence Prevents Keychain/Session Overwrite

    func testP1_1ConcurrentLoginsMonotonicSequencePreventsStaleOverwrite() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let token1 = "lr_app_" + String(repeating: "1", count: 43)
        let token2 = "lr_app_" + String(repeating: "2", count: 43)
        let token3 = "lr_app_" + String(repeating: "3", count: 43)
        let login1Gate = RegressionGate()
        let login3Gate = RegressionGate()

        let transport = RegressionHTTPTransport { req in
            let bodyObj = (try? JSONSerialization.jsonObject(with: req.httpBody ?? Data()) as? [String: String]) ?? [:]
            let user = bodyObj["username"] ?? ""
            if user == "user1" {
                await login1Gate.wait()
                return (regLoginPayload(username: "user1", sessionId: "ses_1", token: token1), regHTTPResponse(url: req.url!, status: 200))
            }
            if user == "user3" {
                await login3Gate.wait()
                return (regLoginPayload(username: "user3", sessionId: "ses_3", token: token3), regHTTPResponse(url: req.url!, status: 200))
            }
            return (regLoginPayload(username: "user2", sessionId: "ses_2", token: token2), regHTTPResponse(url: req.url!, status: 200))
        }

        let keychain = InMemoryKeychainStore()
        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: keychain,
            cacheStore: MailCacheStore(baseDirectory: tempDir),
            contactIndex: LocalContactIndex(baseDirectory: tempDir),
            quickLookStore: QuickLookTempStore(temporaryDirectory: tempDir),
            preferences: makePreferences(),
            clock: { fixedNow }
        )

        // Start slow login1 (user1), then immediately complete login2 (user2)
        let task1 = Task<APIError?, Never> {
            do {
                _ = try await coordinator.login(address: "https://mail.example.org", username: "user1", password: "pw")
                return nil
            } catch let err as APIError {
                return err
            } catch {
                return nil
            }
        }
        try await Task.sleep(for: .milliseconds(30))

        _ = try await coordinator.login(address: "https://mail.example.org", username: "user2", password: "pw")
        XCTAssertEqual(coordinator.session?.username, "user2")
        XCTAssertEqual(keychain.load(now: fixedNow)?.token, token2)

        // Release slow login1 -> MUST be discarded, Keychain and session MUST remain user2!
        await login1Gate.open()
        let err1 = await task1.value
        XCTAssertEqual(err1, .cancelled)
        XCTAssertEqual(coordinator.session?.username, "user2")
        XCTAssertEqual(keychain.load(now: fixedNow)?.token, token2)

        // Start slow login3 then immediately logout -> login3 MUST NOT resurrect logged-out session!
        let task3 = Task<APIError?, Never> {
            do {
                _ = try await coordinator.login(address: "https://mail.example.org", username: "user3", password: "pw")
                return nil
            } catch let err as APIError {
                return err
            } catch {
                return nil
            }
        }
        try await Task.sleep(for: .milliseconds(30))
        await coordinator.logout()
        await login3Gate.open()
        let err3 = await task3.value
        XCTAssertEqual(err3, .cancelled)
        XCTAssertFalse(coordinator.isAuthenticated)
        XCTAssertNil(keychain.load(now: fixedNow))
    }

    // MARK: - P1-2: Token Rotation Coalescing & Pre-Rotation Late 401 Never Wipes Rotated Token

    func testP1_2TokenRotationCoalescesAndOldTokenLate401NeverLogsOut() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let tokenV1 = "lr_app_" + String(repeating: "V", count: 42) + "1"
        let tokenV2 = "lr_app_" + String(repeating: "V", count: 42) + "2"

        let preRotationReqGate = RegressionGate()
        let refreshGate = RegressionGate()
        let early401DuringRefreshGate = RegressionGate()

        let transport = RegressionHTTPTransport { req in
            let path = req.url?.path ?? ""
            let auth = req.value(forHTTPHeaderField: "Authorization") ?? ""

            if path.hasSuffix("/api/mobile/auth/refresh") {
                await refreshGate.wait()
                return (regLoginPayload(username: "alice", sessionId: "ses_rot", token: tokenV2), regHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/api/pre-rotation-get") {
                if auth == "Bearer \(tokenV1)" {
                    await preRotationReqGate.wait()
                    // Server already replaced token_hash with tokenV2 -> rejects tokenV1 with 401!
                    let errBody = try JSONSerialization.data(withJSONObject: ["code": "session_expired", "error": "session_expired"])
                    return (errBody, regHTTPResponse(url: req.url!, status: 401))
                }
                return (Data("{\"ok\":true}".utf8), regHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/api/early-401-during-refresh") {
                // Returns 401 for tokenV1 BEFORE refresh finishes on client!
                await early401DuringRefreshGate.wait()
                let errBody = try JSONSerialization.data(withJSONObject: ["code": "session_expired", "error": "session_expired"])
                return (errBody, regHTTPResponse(url: req.url!, status: 401))
            }
            // Request coalesced during refresh MUST carry tokenV2
            if path.hasSuffix("/api/coalesced-during-refresh") {
                if auth == "Bearer \(tokenV2)" {
                    return (Data("{\"coalesced\":true}".utf8), regHTTPResponse(url: req.url!, status: 200))
                }
                let errBody = try JSONSerialization.data(withJSONObject: ["code": "session_expired", "error": "session_expired"])
                return (errBody, regHTTPResponse(url: req.url!, status: 401))
            }
            return (Data("{}".utf8), regHTTPResponse(url: req.url!, status: 200))
        }

        let site = try SiteURL("https://mail.example.org")
        let initial = NativeSessionRecord(
            site: site,
            token: tokenV1,
            sessionId: "ses_rot",
            subjectId: "alice",
            username: "alice",
            platform: "macos",
            deviceLabel: "Mac",
            expiresAt: fixedNow.addingTimeInterval(30 * 86_400),
            absoluteExpiresAt: fixedNow.addingTimeInterval(90 * 86_400),
            lastRotatedAt: fixedNow.addingTimeInterval(-10 * 86_400),
            totpEnabled: false,
            remainingRecoveryCodes: 0,
            reauthExpiresAt: nil
        )
        let keychain = InMemoryKeychainStore(initial: initial)
        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: keychain,
            cacheStore: MailCacheStore(baseDirectory: tempDir),
            contactIndex: LocalContactIndex(baseDirectory: tempDir),
            quickLookStore: QuickLookTempStore(temporaryDirectory: tempDir),
            preferences: makePreferences(),
            clock: { fixedNow }
        )

        // 1. Launch pre-rotation GET & pre-rotation POST using tokenV1
        let preRotGetTask = Task { try await coordinator.request("/api/pre-rotation-get") }
        let early401PostTask = Task<APIError?, Never> {
            do {
                _ = try await coordinator.request("/api/early-401-during-refresh", method: "POST", body: Data("{}".utf8))
                return nil
            } catch let err as APIError { return err }
            catch { return nil }
        }
        try await Task.sleep(for: .milliseconds(30))

        // 2. Start in-place token rotation (stalls at refreshGate)
        let refreshTask = Task { await coordinator.refreshTokenIfNeeded(force: true) }
        try await Task.sleep(for: .milliseconds(30))

        // 3. Launch a new request WHILE rotation is in flight -> must wait & use tokenV2!
        let coalescedTask = Task { try await coordinator.request("/api/coalesced-during-refresh") }

        // 4. Release early401PostTask while refresh is STILL in flight -> must await refresh, see tokenVersion changed, and NOT log out!
        await early401DuringRefreshGate.open()
        try await Task.sleep(for: .milliseconds(30))

        // 5. Complete rotation to tokenV2
        await refreshGate.open()
        await refreshTask.value

        let postErr = await early401PostTask.value
        XCTAssertEqual(postErr, .cancelled)
        XCTAssertTrue(coordinator.isAuthenticated)
        XCTAssertEqual(coordinator.session?.token, tokenV2)

        // 6. Coalesced request received tokenV2 and succeeded!
        let coalescedData = try await coalescedTask.value
        XCTAssertTrue(String(decoding: coalescedData, as: UTF8.self).contains("coalesced"))

        // 7. Now release late 401 from pre-rotation GET -> must NOT log out, retries once with tokenV2 and succeeds!
        await preRotationReqGate.open()
        let retriedData = try await preRotGetTask.value
        XCTAssertTrue(String(decoding: retriedData, as: UTF8.self).contains("ok"))
        XCTAssertTrue(coordinator.isAuthenticated)
        XCTAssertEqual(keychain.load(now: fixedNow)?.token, tokenV2)
    }

    // MARK: - P1-3: `/api/auth/reauth` Returning `401 session_expired` Triggers Session Logout & Cleanup

    func testP1_3Reauth401SessionExpiredTriggersLogoutAndWipe() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let token = "lr_app_" + String(repeating: "E", count: 43)
        let site = try SiteURL("https://mail.example.org")
        let initial = NativeSessionRecord(
            site: site,
            token: token,
            sessionId: "ses_reauth_exp",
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
        let keychain = InMemoryKeychainStore(initial: initial)
        let cache = MailCacheStore(baseDirectory: tempDir)
        let contacts = LocalContactIndex(baseDirectory: tempDir)
        let transport = RegressionHTTPTransport { req in
            let body = try JSONSerialization.data(withJSONObject: [
                "code": "session_expired",
                "error": "session_expired",
                "message": "unauthorized"
            ])
            return (body, regHTTPResponse(url: req.url!, status: 401))
        }

        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: keychain,
            cacheStore: cache,
            contactIndex: contacts,
            quickLookStore: QuickLookTempStore(temporaryDirectory: tempDir),
            preferences: makePreferences(),
            clock: { fixedNow }
        )
        let scope = try XCTUnwrap(coordinator.currentScope)
        await cache.saveNavigation(MailNavigation(accounts: [], folders: [], unified: ["inbox": 5]), scope: scope, now: fixedNow)

        do {
            _ = try await coordinator.reauthenticate(password: "correct-password")
            XCTFail("Expected sessionExpired")
        } catch let err as APIError {
            XCTAssertTrue(err.isTerminalSessionExpiry, "401 session_expired on reauth MUST be classified as sessionExpired, not invalidCredentials")
        }

        XCTAssertFalse(coordinator.isAuthenticated)
        XCTAssertNil(keychain.load(now: fixedNow))
        let navAfter = await cache.loadNavigation(scope: scope)
        XCTAssertNil(navAfter)
    }

    // MARK: - P1-4: Reauth Host Stack Routes to Settings Sheet & Unblocks Continuation on Pop

    func testP1_4ReauthHostStackRoutesToSettingsAndResumesContinuationOnPop() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let token = "lr_app_" + String(repeating: "H", count: 43)
        let site = try SiteURL("https://mail.example.org")
        let initial = NativeSessionRecord(
            site: site,
            token: token,
            sessionId: "ses_host",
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
        let transport = RegressionHTTPTransport { req in
            let body = try JSONSerialization.data(withJSONObject: [
                "code": "reauth_required",
                "error": "reauth_required",
                "details": ["reauth_window_seconds": 600]
            ])
            return (body, regHTTPResponse(url: req.url!, status: 403))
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

        coordinator.pushReauthHost("settings-sheet-1")
        XCTAssertEqual(coordinator.currentReauthHostID, "settings-sheet-1")

        let opTask = Task<APIError?, Never> {
            do {
                try await coordinator.revokeSession(id: "ses_other", isCurrent: false)
                return nil
            } catch let err as APIError { return err }
            catch { return nil }
        }
        try await Task.sleep(for: .milliseconds(30))

        // Reauth sheet MUST target settings-sheet-1 rather than root!
        XCTAssertEqual(coordinator.pendingReauth?.hostID, "settings-sheet-1")

        // Closing Settings sheet pops host -> continuation MUST resume with cancel instead of hanging!
        coordinator.popReauthHost("settings-sheet-1")
        let result = await opTask.value
        XCTAssertEqual(result, .cancelled)
        XCTAssertNil(coordinator.pendingReauth)
        XCTAssertEqual(coordinator.currentReauthHostID, "root")
    }

    // MARK: - P1-5: Cold-Start Biometric Lock & Background-Only Privacy Mask

    func testP1_5ColdStartBiometricLockAndBackgroundOnlyMask() {
        let prefs = makePreferences()
        prefs.biometricLockEnabled = true
        prefs.privacyMaskEnabled = true

        // Cold start with active session & biometric lock enabled -> MUST start locked immediately!
        let overlay = AppSecurityOverlayState(biometricLockEnabled: prefs.biometricLockEnabled, isAuthenticated: true)
        XCTAssertTrue(overlay.isBiometricLocked)

        // Unlock succeeds
        overlay.isBiometricLocked = false

        // `.inactive` (Notification Center / Face ID prompt) MUST NOT trigger privacy mask!
        _ = overlay.updateIOSPhase(.inactive, preferences: prefs, isAuthenticated: true)
        XCTAssertFalse(overlay.isPrivacyMaskActive)
        XCTAssertFalse(overlay.isBiometricLocked)

        // `.background` triggers privacy mask
        let t0 = Date(timeIntervalSince1970: 1_700_000_000)
        _ = overlay.updateIOSPhase(.background, preferences: prefs, isAuthenticated: true, now: t0)
        XCTAssertTrue(overlay.isPrivacyMaskActive)

        // Returning after timeout locks again and clears background mask
        let needsUnlock = overlay.updateIOSPhase(.active, preferences: prefs, isAuthenticated: true, now: t0.addingTimeInterval(120))
        XCTAssertTrue(needsUnlock)
        XCTAssertTrue(overlay.isBiometricLocked)
        XCTAssertFalse(overlay.isPrivacyMaskActive)
    }

    // MARK: - P1-6: QuickLook Leave Cancels Download & Prevents Stale Dir Recreation

    func testP1_6QuickLookInvalidateCancelsDownloadAndPreventsTempRecreation() async throws {
        let qlStore = QuickLookTempStore(temporaryDirectory: tempDir)
        let controller = QuickLookSessionController(store: qlStore)
        let originalSessionDir = qlStore.sessionDirectory(viewerSessionID: controller.viewerSessionID)
        let gate = RegressionGate()

        controller.openOrDownload(
            attachmentID: "att_slow",
            filename: "invoice.pdf",
            fetcher: {
                await gate.wait()
                return Data("LATE_PDF_BYTES".utf8)
            },
            onError: { XCTFail("Unexpected error: \($0)") }
        )
        try await Task.sleep(for: .milliseconds(30))
        XCTAssertTrue(controller.downloadingIDs.contains("att_slow"))

        // User leaves detail view -> invalidateAndCleanup bumps gen, rotates viewerSessionID, cancels download
        let genBefore = controller.generation
        controller.invalidateAndCleanup()
        XCTAssertGreaterThan(controller.generation, genBefore)
        XCTAssertTrue(controller.downloadingIDs.isEmpty)

        // Now release late download -> MUST NOT recreate originalSessionDir or write temp file!
        await gate.open()
        try await Task.sleep(for: .milliseconds(50))

        XCTAssertFalse(FileManager.default.fileExists(atPath: originalSessionDir.path))
        XCTAssertTrue(controller.downloadedURLs.isEmpty)
        XCTAssertNil(controller.previewURL)
    }

    // MARK: - P1-7: Inline Image Atomic Reservation & Release

    func testP1_7InlineImageBudgetAtomicReservationAndActualByteCap() {
        let budget = InlineImageBudget(maxSingleBytes: 5 * 1024 * 1024, maxTotalBytes: 8 * 1024 * 1024, maxCount: 3)

        // Reserve 3 MiB + 3 MiB concurrently -> 6 MiB reserved
        let r1 = budget.tryReserve(attachmentID: "a1", estimatedBytes: 3 * 1024 * 1024)
        let r2 = budget.tryReserve(attachmentID: "a2", estimatedBytes: 3 * 1024 * 1024)
        XCTAssertNotNil(r1)
        XCTAssertNotNil(r2)

        // 3rd concurrent 3 MiB reservation would exceed 8 MiB -> rejected BEFORE any download starts!
        let r3 = budget.tryReserve(attachmentID: "a3", estimatedBytes: 3 * 1024 * 1024)
        XCTAssertNil(r3)
        XCTAssertEqual(budget.snapshot.reservedBytes, 6 * 1024 * 1024)
        XCTAssertEqual(budget.snapshot.reservedCount, 2)

        // Release r1 (e.g. cancelled/failed download) -> budget freed, now 3 MiB succeeds!
        budget.release(r1!)
        XCTAssertEqual(budget.snapshot.reservedBytes, 3 * 1024 * 1024)
        let r4 = budget.tryReserve(attachmentID: "a4", estimatedBytes: 3 * 1024 * 1024)
        XCTAssertNotNil(r4)

        // Server lies about size: estimated 3 MiB, actual 6 MiB (> 5 MiB single cap) -> finalize rejects & releases slot!
        let oversizedData = Data(repeating: 0x01, count: 6 * 1024 * 1024)
        XCTAssertFalse(budget.finalize(r4!, data: oversizedData, mimeType: "image/png"))
        XCTAssertEqual(budget.snapshot.usedBytes, 0)
        XCTAssertEqual(budget.snapshot.reservedCount, 1) // only r2 still reserved

        // Finalize r2 cleanly
        let okData = Data(repeating: 0x02, count: 2 * 1024 * 1024)
        XCTAssertTrue(budget.finalize(r2!, data: okData, mimeType: "image/png"))
        XCTAssertEqual(budget.snapshot.usedBytes, 2 * 1024 * 1024)
        XCTAssertEqual(budget.snapshot.loadedCount, 1)
        XCTAssertEqual(budget.snapshot.reservedCount, 0)

        // Count cap = 3: 2 more small reservations succeed (total 3), 4th rejected immediately!
        let c1 = budget.tryReserve(attachmentID: "c1", estimatedBytes: 100)
        let c2 = budget.tryReserve(attachmentID: "c2", estimatedBytes: 100)
        let c3 = budget.tryReserve(attachmentID: "c3", estimatedBytes: 100)
        XCTAssertNotNil(c1)
        XCTAssertNotNil(c2)
        XCTAssertNil(c3)
    }

    // MARK: - P1-8: Rich Draft Conversion Digest Guard

    func testP1_8RichDraftConversionRejectsMissingOrChangedDigest() throws {
        let fetched = ComposeDraft(id: "d1", account_id: "a1", html_body: "<p>Updated</p>", content_digest: "sha256:new")

        XCTAssertNoThrow(try ComposeSecurity.validateRichDraftConversion(expectedDigest: "sha256:new", fetchedDraft: fetched))
        XCTAssertThrowsError(try ComposeSecurity.validateRichDraftConversion(expectedDigest: "", fetchedDraft: fetched))
        XCTAssertThrowsError(try ComposeSecurity.validateRichDraftConversion(expectedDigest: "sha256:stale", fetchedDraft: fetched))
    }

    // MARK: - P1-10: View Switch Prevents Stale Optimistic Rollback & Cache Pollution

    func testP1_10ViewSwitchPreventsStaleRollbackContaminatingNewView() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let token = "lr_app_" + String(repeating: "M", count: 43)
        let flagFailGate = RegressionGate()

        let transport = RegressionHTTPTransport { req in
            let path = req.url?.path ?? ""
            let query = req.url?.query ?? ""
            if path.hasSuffix("/api/nav/tree") {
                let nav: [String: Any] = [
                    "unified": ["inbox": 1, "inbox_unread": 1, "sent": 1, "all": 2],
                    "folders": [],
                    "accounts": [["id": "a1", "name": "Personal", "email": "me@example.org", "unread_count": 1, "sensitivity": "personal"]]
                ]
                return (try JSONSerialization.data(withJSONObject: nav), regHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/api/messages") && query.contains("view=inbox") {
                let page: [String: Any] = [
                    "items": [[
                        "id": "m_inbox", "account_id": "a1", "account_name": "Personal", "account_sensitivity": "personal",
                        "from_text": "a@example.org", "to_text": "me@example.org", "subject": "Inbox Mail", "snippet": "S1",
                        "date_utc": "2026-12-30T01:00:00Z", "is_sent": false, "is_read": false, "is_starred": false,
                        "state": "ARCHIVED_LOCAL", "inbox_active": true, "has_attachments": false, "attachment_count": 0, "folders": []
                    ]],
                    "total": 1, "limit": 40, "offset": 0
                ]
                return (try JSONSerialization.data(withJSONObject: page), regHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/api/messages") && query.contains("view=sent") {
                let page: [String: Any] = [
                    "items": [[
                        "id": "m_sent", "account_id": "a1", "account_name": "Personal", "account_sensitivity": "personal",
                        "from_text": "me@example.org", "to_text": "b@example.org", "subject": "Sent Mail", "snippet": "S2",
                        "date_utc": "2026-12-30T01:10:00Z", "is_sent": true, "is_read": true, "is_starred": false,
                        "state": "ARCHIVED_LOCAL", "inbox_active": false, "has_attachments": false, "attachment_count": 0, "folders": []
                    ]],
                    "total": 1, "limit": 40, "offset": 0
                ]
                return (try JSONSerialization.data(withJSONObject: page), regHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/flags") {
                await flagFailGate.wait()
                return (Data("{\"error\":\"db busy\"}".utf8), regHTTPResponse(url: req.url!, status: 500))
            }
            return (Data("{}".utf8), regHTTPResponse(url: req.url!, status: 200))
        }

        let site = try SiteURL("https://mail.example.org")
        let initial = NativeSessionRecord(
            site: site, token: token, sessionId: "ses_store", subjectId: "alice", username: "alice",
            platform: "macos", deviceLabel: "Mac",
            expiresAt: fixedNow.addingTimeInterval(30 * 86_400),
            absoluteExpiresAt: fixedNow.addingTimeInterval(90 * 86_400),
            lastRotatedAt: fixedNow, totpEnabled: false, remainingRecoveryCodes: 0, reauthExpiresAt: nil
        )
        let cache = MailCacheStore(baseDirectory: tempDir)
        let coordinator = SessionCoordinator(
            transport: transport,
            keychain: InMemoryKeychainStore(initial: initial),
            cacheStore: cache,
            contactIndex: LocalContactIndex(baseDirectory: tempDir),
            quickLookStore: QuickLookTempStore(temporaryDirectory: tempDir),
            preferences: makePreferences(),
            clock: { fixedNow }
        )
        let store = MailStore(session: coordinator)

        // 1. Load Inbox
        await store.refresh()
        XCTAssertEqual(store.rows.map(\.id), ["m_inbox"])
        let inboxMail = store.rows[0]

        // 2. Start optimistic mark-read on Inbox (stalls at flagFailGate)
        let staleFlagTask = Task {
            _ = try? await store.setFlag(inboxMail, read: true)
        }
        try await Task.sleep(for: .milliseconds(30))

        // 3. Switch to Sent box and finish loading Sent
        store.filter = MailFilter(box: .sent)
        await store.refresh()
        XCTAssertEqual(store.rows.map(\.id), ["m_sent"])

        // 4. Fail the stale Inbox flag mutation -> MUST NOT pollute Sent rows or Sent cache!
        await flagFailGate.open()
        await staleFlagTask.value

        XCTAssertEqual(store.rows.map(\.id), ["m_sent"])
        let scope = try XCTUnwrap(coordinator.currentScope)
        let sentCached = await cache.loadBucket(filter: MailFilter(box: .sent), scope: scope, now: fixedNow)
        XCTAssertEqual(sentCached?.rows.map(\.id), ["m_sent"])
    }

    // MARK: - P1-11: Revoked Scope Cannot Resurrect Contacts or Cache After Logout

    func testP1_11RevokedScopeRejectsLateContactIngestAndCacheWrite() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let cache = MailCacheStore(baseDirectory: tempDir)
        let contacts = LocalContactIndex(baseDirectory: tempDir)
        let scope = SessionScope(origin: "https://mail.example.org", subjectId: "alice", sessionId: "ses_revoked", sessionGen: 1)

        // Populate initial data
        _ = await contacts.ingest(addresses: [MailAddress(address: "old@example.org", name: "Old")], scope: scope, now: fixedNow)
        let item = MailItem(id: "m1", accountId: "a1", accountSensitivity: "personal", subject: "S", snippet: "ok")
        await cache.saveBucket(filter: MailFilter(), rows: [item], total: 1, workAccountIDs: [], scope: scope, now: fixedNow)

        // Logout revokes the scope in both stores
        await cache.revoke(scope: scope)
        await contacts.revoke(scope: scope)

        // Simulate a late resumed task attempting to ingest contacts & write cache for the revoked scope!
        await contacts.ingest(
            messages: [MailItem(id: "m2", accountId: "a1", from: [MailAddress(address: "late@example.org", name: "Late")])],
            scope: scope,
            now: fixedNow
        )
        await cache.saveBucket(filter: MailFilter(), rows: [item], total: 1, workAccountIDs: [], scope: scope, now: fixedNow)

        // Both MUST stay completely empty and nothing resurrected on disk!
        let countAfter = await contacts.count(scope: scope)
        XCTAssertEqual(countAfter, 0)
        let suggestions = await contacts.suggest(query: "late", scope: scope)
        XCTAssertTrue(suggestions.isEmpty)
        let bucketAfter = await cache.loadBucket(filter: MailFilter(), scope: scope, now: fixedNow)
        XCTAssertNil(bucketAfter)
    }

    // MARK: - R2 P0: Switching Server While Rotation Blocks Aborts Waiting Reauth/TOTP With ZERO HTTP Requests

    func testR2P0RotationBlockedServerSwitchAbortsReauthAndTOTPWithZeroRequests() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let tokenA = "lr_app_" + String(repeating: "A", count: 43)
        let tokenA2 = "lr_app_" + String(repeating: "A", count: 42) + "2"
        let tokenB = "lr_app_" + String(repeating: "B", count: 43)

        let refreshStarted = RegressionGate()
        let refreshRelease = RegressionGate()

        let transport = RegressionHTTPTransport { req in
            let host = req.url?.host ?? ""
            let path = req.url?.path ?? ""
            if path.hasSuffix("/api/mobile/auth/login") {
                if host == "server-a.example.org" {
                    return (regLoginPayload(username: "alice", sessionId: "ses_a", token: tokenA), regHTTPResponse(url: req.url!, status: 200))
                } else {
                    return (regLoginPayload(username: "bob", sessionId: "ses_b", token: tokenB), regHTTPResponse(url: req.url!, status: 200))
                }
            }
            if path.hasSuffix("/api/mobile/auth/refresh") {
                await refreshStarted.open()
                await refreshRelease.wait()
                try Task.checkCancellation()
                return (regLoginPayload(username: "alice", sessionId: "ses_a", token: tokenA2), regHTTPResponse(url: req.url!, status: 200))
            }
            if path.hasSuffix("/api/auth/sessions/ses_other") && host == "server-a.example.org" {
                let body = try JSONSerialization.data(withJSONObject: [
                    "code": "reauth_required",
                    "error": "reauth_required",
                    "details": ["reauth_window_seconds": 600]
                ])
                return (body, regHTTPResponse(url: req.url!, status: 403))
            }
            return (Data("{}".utf8), regHTTPResponse(url: req.url!, status: 200))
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

        // 1. Login to Server A and start a blocked token rotation on Server A.
        _ = try await coordinator.login(address: "https://server-a.example.org", username: "alice", password: "pwA")
        let rotationTask = Task { await coordinator.refreshTokenIfNeeded(force: true) }
        await refreshStarted.wait()

        // 2. While Server A's rotation is blocked, invoke reauth / TOTP / recovery-code calls WITHOUT explicit expectedScope.
        let reauthTask = Task<APIError?, Never> {
            do {
                _ = try await coordinator.reauthenticate(password: "SERVER_A_SECRET_PASSWORD")
                return nil
            } catch let err as APIError { return err }
            catch { return nil }
        }
        let disableTOTPTask = Task<APIError?, Never> {
            do {
                try await coordinator.disableTOTP(totpCode: "123456", recoveryCode: "AAAA-BBBB-CCCC")
                return nil
            } catch let err as APIError { return err }
            catch { return nil }
        }
        let regenRecoveryTask = Task<APIError?, Never> {
            do {
                _ = try await coordinator.regenerateRecoveryCodes(totpCode: "654321")
                return nil
            } catch let err as APIError { return err }
            catch { return nil }
        }

        try await Task.sleep(for: .milliseconds(40))

        // 3. Switch directly to Server B while rotation is still blocked (and also release old gate afterward).
        _ = try await coordinator.login(address: "https://server-b.example.org", username: "bob", password: "pwB")
        await refreshRelease.open()
        await rotationTask.value

        let reauthErr = await reauthTask.value
        let disableErr = await disableTOTPTask.value
        let regenErr = await regenRecoveryTask.value

        XCTAssertEqual(reauthErr, .cancelled)
        XCTAssertEqual(disableErr, .cancelled)
        XCTAssertEqual(regenErr, .cancelled)

        // 4. CRITICAL: Verify ZERO HTTP requests were sent for reauth, TOTP disable, or recovery codes (neither to A nor to B)!
        let allRequests = await transport.recordedRequests()
        let sensitivePaths = ["/api/auth/reauth", "/api/auth/totp/disable", "/api/auth/totp/recovery-codes"]
        let leakedOrSent = allRequests.filter { req in
            let path = req.url?.path ?? ""
            return sensitivePaths.contains(where: { path.hasSuffix($0) })
        }
        XCTAssertTrue(leakedOrSent.isEmpty, "Expected 0 HTTP requests for waiting reauth/TOTP after server switch, got: \(leakedOrSent.compactMap(\.url?.absoluteString))")

        // 5. Also verify 403 reauth_required replay strictly aborts if server switches during interactive reauth.
        _ = try await coordinator.login(address: "https://server-a.example.org", username: "alice", password: "pwA")
        coordinator.customReauthPrompter = { _ in
            _ = try? await coordinator.login(address: "https://server-b.example.org", username: "bob", password: "pwB")
            return true
        }
        do {
            try await coordinator.revokeSession(id: "ses_other", isCurrent: false)
            XCTFail("Expected cancelled when session switched before 403 replay")
        } catch let err as APIError {
            XCTAssertEqual(err, .cancelled)
        }
        let postReplayRequests = await transport.recordedRequests()
        let replayedToB = postReplayRequests.filter { $0.url?.host == "server-b.example.org" && ($0.url?.path.contains("/api/auth/sessions/") == true) }
        XCTAssertTrue(replayedToB.isEmpty, "403 replay MUST NOT execute against Server B")
    }

    // MARK: - R2 P1-4: Request-ID-Scoped Reauth Dismissal & Nested Security Center Host Stack

    func testR2P1_4ReauthFinishByRequestIDIgnoresStaleDismissAndPreservesSettingsHost() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let token = "lr_app_" + String(repeating: "R", count: 43)
        let site = try SiteURL("https://mail.example.org")
        let initial = NativeSessionRecord(
            site: site, token: token, sessionId: "ses_r2_p14", subjectId: "alice", username: "alice",
            platform: "ios", deviceLabel: "iPhone",
            expiresAt: fixedNow.addingTimeInterval(30 * 86_400),
            absoluteExpiresAt: fixedNow.addingTimeInterval(90 * 86_400),
            lastRotatedAt: fixedNow, totpEnabled: false, remainingRecoveryCodes: 0, reauthExpiresAt: nil
        )
        let transport = RegressionHTTPTransport { req in
            let body = try JSONSerialization.data(withJSONObject: [
                "code": "reauth_required",
                "error": "reauth_required",
                "details": ["reauth_window_seconds": 600]
            ])
            return (body, regHTTPResponse(url: req.url!, status: 403))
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

        // Settings NavigationStack pushes settings host; TOTP enrollment sheet pushes nested host on top.
        coordinator.pushReauthHost("settings-nav")
        coordinator.pushReauthHost("security-enroll-1")
        XCTAssertEqual(coordinator.currentReauthHostID, "security-enroll-1")

        let op1 = Task<APIError?, Never> {
            do {
                _ = try await coordinator.confirmTOTPEnrollment(enrollmentId: "e1", totpCode: "123456")
                return nil
            } catch let err as APIError { return err }
            catch { return nil }
        }
        try await Task.sleep(for: .milliseconds(30))
        let req1 = try XCTUnwrap(coordinator.pendingReauth)
        XCTAssertEqual(req1.hostID, "security-enroll-1")
        XCTAssertEqual(req1.scope, coordinator.currentScope)

        // Closing enroll sheet pops ONLY enroll host -> settings-nav remains active (NOT root!).
        coordinator.popReauthHost("security-enroll-1")
        let op1Err = await op1.value
        XCTAssertEqual(op1Err, .cancelled)
        XCTAssertEqual(coordinator.currentReauthHostID, "settings-nav")

        // Next operation inside SecurityCenterView targets settings-nav.
        let op2 = Task<APIError?, Never> {
            do {
                try await coordinator.revokeMCPToken(id: "tok_1")
                return nil
            } catch let err as APIError { return err }
            catch { return nil }
        }
        try await Task.sleep(for: .milliseconds(30))
        let req2 = try XCTUnwrap(coordinator.pendingReauth)
        XCTAssertEqual(req2.hostID, "settings-nav")
        XCTAssertNotEqual(req2.id, req1.id)

        // Stale onDismiss for req1 MUST NOT cancel active req2!
        coordinator.finishReauthPrompt(requestID: req1.id, succeeded: false)
        XCTAssertEqual(coordinator.pendingReauth?.id, req2.id)

        // Matching request ID finishes req2 cleanly.
        coordinator.finishReauthPrompt(requestID: req2.id, succeeded: false)
        let op2Err = await op2.value
        XCTAssertEqual(op2Err, .cancelled)
        XCTAssertNil(coordinator.pendingReauth)
    }

    // MARK: - R2 P1-7: Outer Cancellation Propagates Into Transport & Pre-Cancelled Task Issues 0 Requests

    func testR2P1_7OuterCancellationPropagatesToUnderlyingTransportAndBlocksCancelledStart() async throws {
        let fixedNow = RFC3339Date.parse("2026-12-30T02:00:00Z")!
        let token = "lr_app_" + String(repeating: "C", count: 43)
        let site = try SiteURL("https://mail.example.org")
        let initial = NativeSessionRecord(
            site: site, token: token, sessionId: "ses_cancel", subjectId: "alice", username: "alice",
            platform: "macos", deviceLabel: "Mac",
            expiresAt: fixedNow.addingTimeInterval(30 * 86_400),
            absoluteExpiresAt: fixedNow.addingTimeInterval(90 * 86_400),
            lastRotatedAt: fixedNow, totpEnabled: false, remainingRecoveryCodes: 0, reauthExpiresAt: nil
        )

        actor CancellableProbeTransport: HTTPTransport {
            private(set) var startedPaths: [String] = []
            private(set) var cancelledCount = 0
            private var inFlightStarted: CheckedContinuation<Void, Never>?
            private var activeContinuation: CheckedContinuation<(Data, HTTPURLResponse), Error>?

            func waitForStart() async {
                if !startedPaths.isEmpty { return }
                await withCheckedContinuation { cont in
                    inFlightStarted = cont
                }
            }

            func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
                startedPaths.append(request.url?.path ?? "")
                if let waiter = inFlightStarted {
                    inFlightStarted = nil
                    waiter.resume()
                }
                return try await withTaskCancellationHandler {
                    try await withCheckedThrowingContinuation { cont in
                        if Task.isCancelled {
                            cancelledCount += 1
                            cont.resume(throwing: CancellationError())
                            return
                        }
                        activeContinuation = cont
                    }
                } onCancel: {
                    Task { await self.handleCancel() }
                }
            }

            private func handleCancel() {
                cancelledCount += 1
                if let cont = activeContinuation {
                    activeContinuation = nil
                    cont.resume(throwing: CancellationError())
                }
            }
        }

        let probe = CancellableProbeTransport()
        let coordinator = SessionCoordinator(
            transport: probe,
            keychain: InMemoryKeychainStore(initial: initial),
            cacheStore: MailCacheStore(baseDirectory: tempDir),
            contactIndex: LocalContactIndex(baseDirectory: tempDir),
            quickLookStore: QuickLookTempStore(temporaryDirectory: tempDir),
            preferences: makePreferences(),
            clock: { fixedNow }
        )
        let scope = try XCTUnwrap(coordinator.currentScope)

        // Part A: Cancelling outer task (as InlineImageSchemeHandler.stop does) MUST cancel underlying transport!
        let outerTask = Task<APIError?, Never> {
            do {
                _ = try await coordinator.request("/api/messages/m1/attachments/att1?inline=1", expectedScope: scope)
                return nil
            } catch let err as APIError { return err }
            catch { return nil }
        }
        await probe.waitForStart()
        outerTask.cancel()
        let outerErr = await outerTask.value
        XCTAssertEqual(outerErr, .cancelled)
        let cancelCount = await probe.cancelledCount
        XCTAssertGreaterThanOrEqual(cancelCount, 1, "Outer Task cancellation MUST propagate to underlying transport task")

        // Part B: An already-cancelled task MUST NEVER start a transport call!
        let preCancelledGate = RegressionGate()
        let preCancelledTask = Task<APIError?, Never> {
            await preCancelledGate.wait()
            do {
                _ = try await coordinator.request("/api/messages/m1/attachments/att2?inline=1", expectedScope: scope)
                return nil
            } catch let err as APIError { return err }
            catch { return nil }
        }
        preCancelledTask.cancel()
        await preCancelledGate.open()
        let preCancelledErr = await preCancelledTask.value
        XCTAssertEqual(preCancelledErr, .cancelled)

        let startedPaths = await probe.startedPaths
        XCTAssertFalse(startedPaths.contains(where: { $0.contains("att2") }), "Cancelled task MUST NOT initiate any transport request")
    }
}
