#if canImport(CryptoKit) && canImport(Security)
import XCTest
@testable import LetterRoostCore

private final class MemoryVault: Vault {
    var values: [String:Data] = [:]
    func read(_ name: String) throws -> Data? {
        if unavailable { throw SyncError.disk }
        return values[name]
    }
    var failRevokeWrite = false
    var unavailable = false
    func store(_ data: Data?, as name: String) throws {
        if unavailable || (failRevokeWrite && name == "revoking" && data != nil) {
            throw SyncError.disk
        }
        values[name] = data
    }
}

final class LiveTests: XCTestCase {
    private let owner = "a@example.invalid"
    private let base = "https://mail.example.invalid:8443/site/hub/"
    private let scopes: Set<String> = ["mail.read","mail.draft","mail.send"]

    func testPhoneInput() throws {
        let site = try Instance.personalSite(base: " https://mail.example.invalid:443/foo ", owner: " " + owner)
        XCTAssertEqual(site.base, "https://mail.example.invalid/foo/")
        XCTAssertEqual(site.owner, owner)
        XCTAssertTrue(site.personal)
        for bad in ["a..b@example.invalid", "a@-bad.example", "a@bad-.example", ".a@example.invalid",
                    "a.@example.invalid", "a+b", "a@localhost", "a@example.invalid|grant"] {
            XCTAssertThrowsError(try Instance.personalSite(base: base, owner: bad))
        }
        for bad in ["http://mail.example.invalid", base + "?x", base + "#x", base + "%2e", base + "../",
                    "https://u:p@a.example", "https://a.example:65536", "https://127.0.0.1"] {
            XCTAssertThrowsError(try Instance.personalSite(base: bad, owner: owner))
        }
    }

    @MainActor
    func testLocalSettingsAndIsolation() async throws {
        let server = BindingServer()
        let first = MemoryVault()
        let other = MemoryVault()
        let original = server.base
        let inbox = Inbox(device: nil, settings: server.settings, transport: server.reply, makeVault: { site in
            site.owner == server.owner && site.base == original ? first : other
        })
        await inbox.connect(base: server.base, browser: server.browser)
        XCTAssertTrue(server.calls.isEmpty)
        inbox.setActive(true)
        await inbox.connect(base: server.base, browser: server.browser)
        try await server.wait(inbox)
        XCTAssertEqual(try server.settings.load()?.base, server.base)
        var pending = DraftRef(id: "d", version: 1, submitted: true)
        pending.identity = "self"
        try first.store(JSONEncoder().encode(pending), as: "draft|a")
        inbox.subject = "unsaved"
        inbox.reviewed = true
        await inbox.logout()
        server.address = "b@example.invalid"
        await inbox.connect(base: server.base, browser: server.browser)
        try await server.wait(inbox)
        XCTAssertEqual(inbox.subject, "")
        XCTAssertFalse(inbox.reviewed)
        XCTAssertNil(try inbox.device?.vault.read("draft|a"))
        XCTAssertEqual(inbox.device?.instance.owner, server.address)
        await inbox.logout()
        server.address = server.owner
        server.base = original + "other/"
        await inbox.connect(base: server.base, browser: server.browser)
        try await server.wait(inbox)
        XCTAssertEqual(inbox.device?.instance.base, server.base)
        XCTAssertNil(inbox.ref)
        await inbox.logout()
        server.base = original
        await inbox.connect(base: server.base, browser: server.browser)
        try await server.wait(inbox)
        XCTAssertEqual(inbox.ref, pending)
        try server.settings.vault.store(Data("bad".utf8), as: "personal")
        let restarted = server.start()
        XCTAssertTrue(restarted.settingsFailed)
        await restarted.connect(base: server.base) { _ in XCTFail(); throw SyncError.invalid }
    }

    @MainActor
    private func waitForReady(_ inbox: Inbox) async throws {
        let deadline = Date().addingTimeInterval(3)
        while !inbox.ready {
            guard Date() < deadline else { throw SyncError.busy }
            await Task.yield()
        }
    }

    @MainActor
    func testSwitchBlockedUntilRevokeSurvivesRestart() async throws {
        let site = try Instance.personalSite(base: base, owner: owner)
        let vault = MemoryVault()
        let settings = Settings(vault: MemoryVault())
        try settings.save(site)
        let client = Device(site, vault: vault) { request in
            if request.url?.path.hasSuffix("/token") == true { return (try self.pair("a","b"), 200) }
            throw URLError(.timedOut)
        }
        let inbox = Inbox(device: client, settings: settings)
        inbox.setActive(true)
        try await waitForReady(inbox)
        try await client.issue([:], allowed: scopes)
        await inbox.connect(base: base + "other/") { _ in XCTFail(); throw SyncError.invalid }
        await inbox.logout()
        XCTAssertTrue(inbox.revoking)
        XCTAssertNil(try vault.read("grant"))
        await inbox.connect(base: base + "other/") { _ in XCTFail(); throw SyncError.invalid }
        var attempts = 0
        let retry = Device(site, vault: vault) { request in
            XCTAssertEqual(request.url?.absoluteString, self.base + "oauth/revoke")
            attempts += 1
            if attempts == 1 { return (Data(#"{"error":"denied"}"#.utf8), 200) }
            return (Data("{}".utf8), 200)
        }
        let restarted = Inbox(device: retry, settings: settings, makeVault: { _ in MemoryVault() })
        restarted.setActive(true)
        try await waitForReady(restarted)
        XCTAssertTrue(restarted.revoking)
        await restarted.connect(base: base + "other/") { _ in XCTFail(); throw SyncError.invalid }
        XCTAssertEqual(try settings.load()?.base, base)
        await restarted.logout()
        XCTAssertTrue(restarted.revoking)
        await restarted.connect(base: base + "other/") { _ in XCTFail(); throw SyncError.invalid }
        await restarted.logout()
        XCTAssertFalse(restarted.revoking)
        XCTAssertFalse(try retry.hasPendingRevoke())
        XCTAssertFalse(restarted.connected)
        XCTAssertNil(try vault.read("grant"))
    }

    func testConfinement() throws {
        let site = try Instance(base: base, owner: owner)
        XCTAssertEqual(try site.endpoint(".well-known/mailhub").absoluteString, base + ".well-known/mailhub")
        for bad in ["http://a.example/", "https://127.0.0.1/", "https://localhost/",
                    "https://sub.localhost/", "https://a@bad.example/", base + "../",
                    base + "%2e%2e/", base + "/", base + "?q", base + "#"] {
            XCTAssertThrowsError(try Instance(base: bad, owner: owner))
        }
        for bad in ["https://bad.example/", "//bad", "../token", "%2f", "a?b", "/token"] {
            XCTAssertThrowsError(try site.endpoint(bad))
        }
        let info = ServiceInfo(versions: ["v1"], capabilities: [], api: "api/v1/",
                               authorize: "oauth/authorize", token: "//bad", revoke: "oauth/revoke")
        XCTAssertFalse(info.supported)
    }

    func testPKCEAndExactSingleUseCallback() throws {
        XCTAssertEqual(Login.challenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"),
                       "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM")
        var login = try Login(scopes: [])
        let site = try Instance(base: base, owner: owner)
        let url = try login.authorize(site)
        XCTAssertTrue(url.absoluteString.hasPrefix(base + "oauth/authorize?"))
        XCTAssertEqual(login.state.count, 43)
        XCTAssertNotEqual(login.state, login.verifier)
        let code = String(repeating: "c", count: 43)
        func callback(_ login: Login) -> String {
            "letterroost-ios://oauth/callback?state=\(login.state)&code=\(code)"
        }
        let good = try XCTUnwrap(URL(string: callback(login)))
        XCTAssertEqual(try login.exchange(good)["code"], code)
        XCTAssertThrowsError(try login.exchange(good))
        for suffix in ["&error=access_denied", "&state=x", "#frag", "&code=z", ""] {
            var other = try Login(scopes: scopes)
            let raw = suffix.isEmpty ? callback(login) : callback(other) + suffix
            XCTAssertThrowsError(try other.exchange(XCTUnwrap(URL(string: raw))))
        }
        for bad in ["oauth:443/callback", "evil/callback", "oauth/callback/", "user@oauth/callback"] {
            var other = try Login(scopes: scopes)
            let raw = callback(other).replacingOccurrences(of: "oauth/callback", with: bad)
            XCTAssertThrowsError(try other.exchange(XCTUnwrap(URL(string: raw))))
        }
    }

    private func pair(_ a: String, _ b: String) throws -> Data {
        try JSONEncoder().encode(Wire.Tokens(device_id: "phone", access_token: String(repeating:a, count:43),
            refresh_token: String(repeating:b, count:43), token_type:"Bearer", expires_in:900,
            scope:"mail.read mail.draft mail.send"))
    }

    @MainActor
    func testRefreshAndLocalLogout() async throws {
        let vault = MemoryVault()
        let site = try Instance(base: base, owner: owner)
        var calls = 0
        let client = Device(site, vault: vault) { request in
            calls += 1
            let path = request.url?.path
            switch calls {
            case 1: return (try self.pair("a","b"), 200)
            case 2: return (Data(), 401)
            case 3:
                XCTAssertNil(vault.values["grant"])
                XCTAssertEqual(path, "/site/hub/oauth/token")
                XCTAssertNil(request.value(forHTTPHeaderField: "Authorization"))
                return (try self.pair("c","d"), 200)
            case 4:
                XCTAssertEqual(request.value(forHTTPHeaderField: "Authorization"),
                               "Bearer " + String(repeating:"c", count:43))
                return (Data("true".utf8), 200)
            default:
                XCTAssertEqual(path, "/site/hub/oauth/revoke")
                XCTAssertNil(vault.values["grant"])
                throw URLError(.timedOut)
            }
        }
        try await client.issue([:], allowed: scopes)
        let ok: Bool = try await client.api("accounts")
        XCTAssertTrue(ok)
        do { try await client.revoke(); XCTFail() } catch is URLError {}
        XCTAssertNil(client.auth)
        XCTAssertEqual(calls, 5)
    }

    @MainActor
    func testLostRotationCannotReplayAfterRestart() async throws {
        let vault = MemoryVault()
        let site = try Instance(base: base, owner: owner)
        var calls = 0
        let client = Device(site, vault: vault) { _ in
            calls += 1
            if calls == 1 { return (try self.pair("a","b"), 200) }
            if calls == 2 { return (Data(), 401) }
            throw URLError(.timedOut)
        }
        try await client.issue([:], allowed: scopes)
        do { let _: Bool = try await client.api("accounts"); XCTFail() } catch is URLError {}
        try client.restore()
        XCTAssertNil(client.auth)
        XCTAssertNil(vault.values["grant"])
        XCTAssertEqual(calls, 3)
        XCTAssertTrue(try client.hasPendingRevoke())
    }

    @MainActor
    func testReadFlagAndScopeIntersection() async throws {
        let site = try Instance(base: base, owner: owner)
        var writes = 0
        var readonly = true
        let client = Device(site, vault: MemoryVault()) { request in
            let url = try XCTUnwrap(request.url)
            XCTAssertTrue(url.absoluteString.hasPrefix(self.base))
            switch url.lastPathComponent {
            case "token":
                let token = Wire.Tokens(device_id:"phone", access_token:String(repeating:"a", count:43),
                    refresh_token:String(repeating:"b", count:43), token_type:"Bearer",
                    expires_in:900, scope:"mail.read mail.modify")
                return (try JSONEncoder().encode(token), 200)
            case "accounts":
                let scopes = readonly ? ["mail.read"] : ["mail.read","mail.modify","mail.send"]
                let account: [String:Any] = ["id":"a", "scopes":scopes,
                    "identities":[["id":"ia","can_send":true,"address":self.owner]]]
                return (try JSONSerialization.data(withJSONObject:["items":[account]]), 200)
            case "flags":
                XCTAssertEqual(request.httpMethod, "PATCH")
                XCTAssertEqual(request.value(forHTTPHeaderField:"If-Match"), "\"1\"")
                let update = try JSONDecoder().decode([String:Bool].self, from:XCTUnwrap(request.httpBody))
                XCTAssertEqual(update, ["read":true])
                writes += 1
            case "m": break
            default: throw SyncError.invalid
            }
            let row = Letter(id:"m", account_id:"a", from:self.owner, subject:"Test",
                received_at:"2026-01-01T00:00:00Z", archive_state:"stored", remote_state:"present",
                folder_ids:["inbox"], version:writes + 1, read:writes > 0, starred:false)
            return (try JSONEncoder().encode(row), 200)
        }
        try await client.issue([:], allowed:["mail.read","mail.modify"])
        let reader = try await client.access()
        let row = try await client.detail("m", reader)
        do { _ = try await client.mark(row, reader); XCTFail() } catch SyncError.locked {}
        readonly = false
        let writer = try await client.access()
        XCTAssertFalse(writer.send)
        let updated = try await client.mark(row, writer)
        XCTAssertTrue(updated.read)
        XCTAssertEqual(writes, 1)
    }

    @MainActor
    func testLostSendIsQueryOnlyAcrossRestart() async throws {
        let vault = MemoryVault()
        let site = try Instance(base: base, owner: owner)
        let rights = Access(account:"a", sender:Reader.Sender(id:"ia", address:owner, can_send:true), scopes:scopes)
        let data = Data(#"{"id":"d","version":1,"account_id":"a","identity_id":"ia","state":"draft","subject":"S","text":"T","to":["a@example.invalid"],"cc":[],"bcc":[],"attachments":[]}"#.utf8)
        var attempts = 0
        let transport: Device.Transport = { request in
            switch request.url?.lastPathComponent {
            case "mailhub":
                return (Data(#"{"versions":["v1"],"api":"api/v1/","authorize":"oauth/authorize","token":"oauth/token","revoke":"oauth/revoke","capabilities":["drafts","send"]}"#.utf8), 200)
            case "accounts":
                return (Data(#"{"items":[{"id":"a","scopes":["mail.read","mail.draft","mail.send"],"identities":[{"id":"ia","address":"a@example.invalid","can_send":true}]}]}"#.utf8), 200)
            case "token": return (try self.pair("a","b"), 200)
            case "drafts": return (data, 201)
            case "d": return (data, 200)
            case "send":
                attempts += 1
                XCTAssertEqual(request.httpMethod, "POST")
                XCTAssertEqual(request.value(forHTTPHeaderField:"If-Match"), "\"1\"")
                XCTAssertNotNil(request.value(forHTTPHeaderField:"Idempotency-Key"))
                throw URLError(.timedOut)
            case "sends", "op":
                XCTAssertEqual(request.httpMethod, "GET")
                return (Data(#"{"id":"op","draft_id":"d","version":1,"state":"unknown"}"#.utf8), 200)
            default: throw SyncError.invalid
            }
        }
        let first = Device(site, vault:vault, transport:transport)
        try await first.discover()
        try await first.issue([:], allowed:scopes)
        let draft = try await first.save(rights, previous:nil, subject:"S", text:"T")
        XCTAssertEqual(try first.review(draft, rights).path, "/site/hub/client-web/send")
        do { try await first.submit(draft, rights); XCTFail() } catch is URLError {}
        let second = Device(site, vault:vault, transport:transport)
        try second.restore()
        try await second.discover()
        for _ in 0..<2 {
            let state = try await second.lookup(rights)
            XCTAssertEqual(state, "unknown")
            do { try await second.submit(draft, rights); XCTFail() } catch SyncError.locked {}
            XCTAssertThrowsError(try second.newDraft(rights))
        }
        XCTAssertEqual(attempts, 1)
        for field in ["to", "cc", "bcc", "attachments", "identity_id", "account_id"] {
            var object = try XCTUnwrap(JSONSerialization.jsonObject(with:data) as? [String:Any])
            if field.hasSuffix("_id") { object[field] = "b" }
            else if field == "attachments" { object[field] = [["name":"file"]] }
            else { object[field] = [owner,owner] }
            let bad = try JSONDecoder().decode(RemoteDraft.self, from:JSONSerialization.data(withJSONObject:object))
            XCTAssertThrowsError(try bad.check(rights))
        }
    }
}
#endif

#if canImport(Combine) && canImport(Security) && canImport(CryptoKit)
// Hold individual responses so a test can change scene phase at the exact
// suspension point. No browser, Keychain or socket is used.
@MainActor
private final class SceneFixture {
    var accountCalls = 0
    var revokeCalls = 0
    var denied = false
    var offline = false
    var hold: String?
    private var waiting: CheckedContinuation<Void, Never>?
    var paused: Bool { waiting != nil }

    func release() {
        let continuation = waiting
        waiting = nil
        continuation?.resume()
    }

    func reply(_ request: URLRequest) async throws -> (Data, Int) {
        let path = try XCTUnwrap(request.url?.lastPathComponent)
        if path == "accounts" { accountCalls += 1 }
        let reject = denied
        let disconnected = offline
        if hold == path {
            hold = nil
            await withCheckedContinuation { waiting = $0 }
        }
        switch path {
        case "revoke":
            revokeCalls += 1
            XCTAssertTrue(String(decoding: request.httpBody ?? Data(), as: UTF8.self)
                .contains("token=" + String(repeating: "b", count: 43)))
            return (Data("{}".utf8), 200)
        case "mailhub":
            return (Data(#"{"versions":["v1"],"api":"api/v1/","authorize":"oauth/authorize","token":"oauth/token","revoke":"oauth/revoke","capabilities":[]}"#.utf8), 200)
        case "accounts":
            if disconnected { throw URLError(.notConnectedToInternet) }
            if reject { return (Data(), 401) }
            return (Data(#"{"items":[{"id":"a","scopes":["mail.read"],"identities":[{"id":"ia","address":"a@example.invalid","can_send":false}]}]}"#.utf8), 200)
        case "token":
            return (Data(#"{"error":"invalid_grant"}"#.utf8), 400)
        case "messages", "m":
            let row = Letter(id:"m", account_id:"a", from:"a@example.invalid", subject:"S",
                received_at:"2026-01-01T00:00:00Z", archive_state:"stored", remote_state:"present",
                folder_ids:["inbox"], version:1, read:false, starred:false, text:"Synthetic")
            if path == "m" { return (try JSONEncoder().encode(row), 200) }
            return (try JSONEncoder().encode(["items":[row]]), 200)
        default: throw SyncError.invalid
        }
    }

    func start() async throws -> Inbox {
        let vault = MemoryVault()
        let site = try Instance(base:"https://mail.example.invalid/site/", owner:"a@example.invalid")
        let pair = Wire.Tokens(device_id:"phone", access_token:String(repeating:"a", count:43),
            refresh_token:String(repeating:"b", count:43), token_type:"Bearer", expires_in:900, scope:"mail.read")
        let grant = Authorization(tokens:pair, expires:Date().addingTimeInterval(900))
        try vault.store(JSONEncoder().encode(grant), as:"grant")
        let client = Device(site, vault:vault) { request in try await self.reply(request) }
        let inbox = Inbox(device:client)
        inbox.setActive(true)
        try await until { inbox.ready }
        XCTAssertEqual(inbox.letters.count, 1)
        return inbox
    }

    func until(_ condition: () -> Bool) async throws {
        let clock = ContinuousClock()
        let deadline = clock.now.advanced(by: .seconds(3))
        while !condition() {
            guard clock.now < deadline else { release(); throw URLError(.timedOut) }
            await Task.yield()
        }
    }
}

final class ForegroundTests: XCTestCase {
    @MainActor
    func testLogoutMarkerFailureBlocksForegroundAndRestart() async throws {
        let server = SceneFixture()
        let inbox = try await server.start()
        let client = try XCTUnwrap(inbox.device)
        let vault = try XCTUnwrap(client.vault as? MemoryVault)
        let calls = server.accountCalls
        await inbox.open("m")
        vault.failRevokeWrite = true
        await inbox.logout()
        XCTAssertTrue(inbox.revoking)
        XCTAssertNil(client.auth)
        XCTAssertFalse(inbox.connected)
        XCTAssertNil(inbox.selected)
        XCTAssertEqual(server.revokeCalls, 0)
        inbox.setActive(false)
        inbox.setActive(true)
        try await server.until { inbox.ready }
        XCTAssertNil(inbox.access)
        XCTAssertTrue(inbox.letters.isEmpty)
        await inbox.run { _, _ in XCTFail("business operation ran while exiting") }
        let next = Device(client.instance, vault: vault) { try await server.reply($0) }
        let restarted = Inbox(device: next)
        restarted.setActive(true)
        try await server.until { restarted.ready }
        XCTAssertTrue(restarted.revoking)
        XCTAssertNil(next.auth)
        XCTAssertNil(restarted.access)
        XCTAssertTrue(restarted.letters.isEmpty)
        XCTAssertEqual(server.accountCalls, calls)
        await restarted.logout()
        XCTAssertEqual(server.revokeCalls, 1)
        XCTAssertFalse(restarted.revoking)
        XCTAssertNil(try vault.read("grant"))
        XCTAssertFalse(try next.hasPendingRevoke())
    }

    @MainActor
    func testLogoutNoPersistenceWarnsAndAllowsOnlyRetry() async throws {
        let server = SceneFixture()
        let inbox = try await server.start()
        let client = try XCTUnwrap(inbox.device)
        let vault = try XCTUnwrap(client.vault as? MemoryVault)
        let calls = server.accountCalls
        vault.unavailable = true
        await inbox.logout()
        XCTAssertTrue(inbox.revoking)
        XCTAssertNil(client.auth)
        XCTAssertFalse(inbox.connected)
        XCTAssertTrue(inbox.status.contains("重启"))
        XCTAssertTrue(inbox.status.contains("网页"))
        inbox.setActive(false)
        inbox.setActive(true)
        try await server.until { inbox.ready }
        XCTAssertTrue(inbox.status.contains("重启"))
        XCTAssertNil(inbox.access)
        XCTAssertTrue(inbox.letters.isEmpty)
        XCTAssertEqual(server.accountCalls, calls)
        await inbox.run { _, _ in XCTFail("business operation ran while exiting") }
        await inbox.connect(base: client.instance.base) { _ in XCTFail(); throw SyncError.invalid }
        vault.unavailable = false
        server.hold = "revoke"
        let retry = Task { await inbox.logout() }
        try await server.until { server.paused }
        XCTAssertTrue(inbox.revoking)
        XCTAssertNil(inbox.access)
        server.release()
        await retry.value
        XCTAssertEqual(server.revokeCalls, 1)
        XCTAssertFalse(inbox.revoking)
        XCTAssertNil(try vault.read("grant"))
        XCTAssertFalse(try client.hasPendingRevoke())
    }

    @MainActor
    func testRevokedAndOfflineNeverRevealOldContent() async throws {
        for revoked in [true, false] {
            let server = SceneFixture()
            let inbox = try await server.start()
            await inbox.open("m")
            XCTAssertEqual(inbox.selected?.text, "Synthetic")
            inbox.setActive(false)
            XCTAssertFalse(inbox.ready)
            server.hold = "accounts"
            server.denied = revoked
            server.offline = !revoked
            inbox.setActive(true)
            XCTAssertFalse(inbox.ready)
            try await server.until { server.paused }
            XCTAssertFalse(inbox.ready)
            server.release()
            try await server.until { inbox.ready }
            XCTAssertNil(inbox.access)
            XCTAssertNil(inbox.selected)
            XCTAssertTrue(inbox.letters.isEmpty)
            XCTAssertEqual(inbox.connected, !revoked)
        }
    }

    @MainActor
    func testRepeatedSwitchesDiscardOldVerification() async throws {
        let server = SceneFixture()
        let inbox = try await server.start()
        server.hold = "accounts"
        inbox.setActive(false)
        inbox.setActive(true)
        try await server.until { server.paused }
        for _ in 0..<3 {
            inbox.setActive(false)
            inbox.setActive(true)
            XCTAssertFalse(inbox.ready)
        }
        server.hold = "accounts"
        server.denied = true
        server.release() // Successful response for the obsolete foreground.
        try await server.until { server.paused }
        XCTAssertFalse(inbox.ready)
        XCTAssertEqual(server.accountCalls, 3)
        server.release()
        try await server.until { inbox.ready }
        XCTAssertNil(inbox.access)
        XCTAssertTrue(inbox.letters.isEmpty)
    }

    @MainActor
    func testBusyDetailCannotPublishAndMustRecheck() async throws {
        let server = SceneFixture()
        let inbox = try await server.start()
        server.hold = "m"
        let detail = Task { await inbox.open("m") }
        try await server.until { server.paused }
        inbox.setActive(false)
        inbox.setActive(true)
        XCTAssertTrue(inbox.busy)
        XCTAssertFalse(inbox.ready)
        server.hold = "accounts"
        server.release()
        await detail.value
        try await server.until { server.paused }
        XCTAssertNil(inbox.selected)
        XCTAssertFalse(inbox.ready)
        server.release()
        try await server.until { inbox.ready }
        XCTAssertNil(inbox.selected)
        XCTAssertNotNil(inbox.access)
        XCTAssertEqual(server.accountCalls, 2)
    }

    @MainActor
    func testStaleSnapshotFinishingInBackgroundIsDiscarded() async throws {
        let server = SceneFixture()
        let inbox = try await server.start()
        server.hold = "messages"
        let refresh = Task { await inbox.run { try await inbox.reload($0, $1) } }
        try await server.until { server.paused }
        inbox.setActive(false)
        server.release()
        await refresh.value
        XCTAssertFalse(inbox.ready)
        XCTAssertNil(inbox.access)
        XCTAssertTrue(inbox.letters.isEmpty)
        server.offline = true
        inbox.setActive(true)
        try await server.until { inbox.ready }
        XCTAssertEqual(server.accountCalls, 3)
        XCTAssertTrue(inbox.letters.isEmpty)
    }
}
#endif

#if canImport(CryptoKit) && canImport(Security) && canImport(Combine)
final class PersonalLiveTests: XCTestCase {
    func testPersonalScopesAndPrefixedLogin() throws {
        let base = "https://mail.example.invalid/site/hub/"
        let site = try Instance(base: base, owner: "a@example.invalid", personal: true)
        XCTAssertTrue(try Login(scopes: []).authorize(site).absoluteString.hasPrefix(base + "oauth/authorize?"))
        let all: Set<String> = ["mail.read", "mail.modify", "mail.draft", "mail.send"]
        let limited: [Set<String>] = [[], ["sync", "pairing"], ["send"]]
        for caps in limited {
            let options = LiveOptions(capabilities: caps)
            XCTAssertEqual(options.scopes(all, personal: true), ["mail.read"])
            XCTAssertFalse(options.upstream)
        }
        let drafts = LiveOptions(capabilities: ["drafts"])
        XCTAssertEqual(drafts.scopes(all, personal: true), ["mail.read", "mail.draft"])
        let personal = LiveOptions(capabilities: ["sync", "pairing", "drafts", "send"])
        XCTAssertTrue(personal.upstream)
        XCTAssertEqual(personal.scopes(all, personal: true), all.subtracting(["mail.modify"]))
        XCTAssertEqual(personal.scopes(["mail.send"], personal: true), ["mail.read"])
        let lab = LiveOptions(capabilities: personal.capabilities.union(["raw"]))
        XCTAssertFalse(lab.upstream)
        XCTAssertEqual(lab.scopes(all, personal: false), all)
    }

    @MainActor
    func testIndependentReceiptRequiresExactCurrentTestAndIdentity() async throws {
        let site = try Instance(base: "https://mail.example.invalid/hub/", owner: "a@example.invalid", personal: true)
        let vault = MemoryVault()
        let scopes: Set<String> = ["mail.read", "mail.draft", "mail.send", "mail.modify"]
        let pair = Wire.Tokens(device_id: "phone", access_token: String(repeating: "a", count: 43),
            refresh_token: String(repeating: "b", count: 43), token_type: "Bearer",
            expires_in: 900, scope: scopes.sorted().joined(separator: " "))
        try vault.store(JSONEncoder().encode(Authorization(tokens: pair, expires: Date().addingTimeInterval(900))),
                        as: "grant")
        var draft: [String:Any] = [:]
        var identity = "self"
        var writable = true
        var scenario = "empty"
        var queries = 0
        var submissions = 0
        let transport: Device.Transport = { request in
            let url = try XCTUnwrap(request.url)
            let path = url.lastPathComponent
            if path != "drafts" && path != "send" { XCTAssertEqual(request.httpMethod, "GET") }
            func json(_ value: [String:Any], _ status: Int = 200) throws -> (Data, Int) {
                (try JSONSerialization.data(withJSONObject: value), status)
            }
            switch path {
            case "mailhub":
                return try json(["versions":["v1"], "api":"api/v1/", "authorize":"oauth/authorize",
                                 "token":"oauth/token", "revoke":"oauth/revoke",
                                 "capabilities":writable ? ["sync","pairing","drafts","send"] : ["sync","pairing"]])
            case "accounts":
                let sender: [String:Any] = ["id":identity, "address":site.owner, "can_send":true]
                let account: [String:Any] = ["id":"a", "scopes":Array(scopes), "identities":[sender]]
                return try json(["items":[account]])
            case "drafts":
                draft = try XCTUnwrap(JSONSerialization.jsonObject(with: XCTUnwrap(request.httpBody)) as? [String:Any])
                draft["id"] = "d"
                draft["version"] = 1
                draft["state"] = "draft"
                draft["attachments"] = [String]()
                return try json(draft, 201)
            case "d": return try json(draft)
            case "send", "op":
                if path == "send" { submissions += 1 }
                return try json(["id":"op", "draft_id":"d", "version":1,
                                 "state":path == "send" ? "queued" : "sent"], path == "send" ? 202 : 200)
            case "messages", "m", "other":
                let text = try XCTUnwrap(draft["text"] as? String)
                func row(_ id: String) -> [String:Any] {
                    ["id":id, "account_id":"a", "from":site.owner, "subject":"Fixture",
                     "received_at":"2026-01-01T00:00:00Z", "archive_state":"stored", "remote_state":"present",
                     "folder_ids":scenario == "sent" ? ["sent","inbox"] : ["inbox"],
                     "version":1, "read":false, "starred":false, "cc":[], "attachments":[],
                     "to":[scenario == "recipient" ? "other@example.invalid" : site.owner],
                     "text":scenario == "old" ? "same subject, different body" :
                        text.replacingOccurrences(of: "\n", with: "\r\n")]
                }
                if path != "messages" {
                    if scenario == "switch" { identity = "new" }
                    return try json(row(path))
                }
                let query = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
                if !query.contains(where: { $0.name == "folder_id" }) { return try json(["items":[row("m")]]) }
                XCTAssertTrue(query.contains(URLQueryItem(name:"folder_id", value:"inbox")))
                XCTAssertTrue(query.contains(URLQueryItem(name:"account_id", value:"a")))
                queries += 1
                if scenario == "error" { return (Data(), 500) }
                if scenario == "empty" { return try json(["items":[]]) }
                if scenario == "duplicate" { return try json(["items":[row("m"),row("other")]]) }
                return try json(["items":[row("m")]])
            default: throw SyncError.invalid
            }
        }
        let client = Device(site, vault:vault, transport:transport)
        try client.restore()
        try await client.discover()
        let rights = try await client.access()
        XCTAssertFalse(rights.modify)
        let saved = try await client.save(rights, previous:nil, subject:"Fixture", text:"Synthetic", testLetter:true)
        XCTAssertTrue(saved.text.hasPrefix("Synthetic\n\nLetterRoost: "))
        XCTAssertNotNil(UUID(uuidString: String(saved.text.suffix(36))))
        try await client.submit(saved, rights)
        _ = try await client.lookup(rights)
        let restarted = Device(site, vault:vault, transport:transport)
        let inbox = Inbox(device:restarted, settings: Settings(vault: MemoryVault()))
        inbox.setActive(true)
        let clock = ContinuousClock()
        let deadline = clock.now.advanced(by: .seconds(3))
        while !inbox.ready {
            guard clock.now < deadline else { throw URLError(.timedOut) }
            await Task.yield()
        }
        XCTAssertEqual(inbox.letters.count, 1)
        XCTAssertEqual(queries, 0)
        XCTAssertTrue(inbox.receipt.contains("未核实"))
        for mode in ["empty", "sent", "old", "recipient", "duplicate", "exact", "error", "exact", "switch"] {
            scenario = mode
            let previous = queries
            await inbox.checkReceipt()
            XCTAssertEqual(queries, previous + 1)
            XCTAssertEqual(inbox.receipt.hasPrefix("已收"), mode == "exact")
            if mode != "exact" { XCTAssertTrue(inbox.receipt.contains("未核实")) }
        }
        XCTAssertNil(inbox.access)
        XCTAssertThrowsError(try restarted.reference(Access(account:"a",
            sender:Reader.Sender(id:"new", address:site.owner, can_send:true), scopes:scopes)))
        writable = false
        identity = "self"
        let previous = queries
        let ref = try XCTUnwrap(restarted.reference(rights))
        do { _ = try await restarted.received(ref, rights); XCTFail() } catch SyncError.locked {}
        XCTAssertEqual(queries, previous)
        XCTAssertEqual(submissions, 1)
    }
}
#endif

#if canImport(CryptoKit) && canImport(Security) && canImport(Combine)
@MainActor
private final class BindingServer {
    var base = "https://mail.example.invalid/prefix/hub/"
    let owner = "a@example.invalid"
    let settings = Settings(vault: MemoryVault())
    let vault = MemoryVault()
    var calls = [String]()
    var identity = "self"
    var account = "a"
    var address = "a@example.invalid"
    var people = 1
    var accounts = 1
    var revokeFails = false
    var scope = "mail.read"
    var challenge = ""

    func start() -> Inbox {
        let inbox = Inbox(device: nil, settings: settings, transport: reply) { _ in self.vault }
        inbox.loadSettings()
        inbox.setActive(true)
        return inbox
    }

    func wait(_ inbox: Inbox) async throws {
        let deadline = Date().addingTimeInterval(3)
        while !inbox.ready || inbox.busy {
            guard Date() < deadline else { throw SyncError.busy }
            await Task.yield()
        }
    }

    func browser(_ url: URL) throws -> URL {
        XCTAssertTrue(url.absoluteString.hasPrefix(base + "oauth/authorize?"))
        let query = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
        func field(_ key: String) throws -> String { try XCTUnwrap(query.first { $0.name == key }?.value) }
        XCTAssertEqual(try field("scope"), scope)
        XCTAssertEqual(try field("code_challenge_method"), "S256")
        challenge = try field("code_challenge")
        calls.append("browser")
        return try XCTUnwrap(URL(string: Login.callback + "?state=" + (try field("state")) +
                                "&code=" + String(repeating: "c", count: 43)))
    }

    func reply(_ request: URLRequest) async throws -> (Data, Int) {
        let url = try XCTUnwrap(request.url)
        XCTAssertTrue(url.absoluteString.hasPrefix(base))
        let path = url.lastPathComponent
        calls.append(path)
        switch path {
        case "mailhub":
            XCTAssertNil(request.value(forHTTPHeaderField: "Authorization"))
            return (Data(#"{"versions":["v1"],"api":"api/v1/","authorize":"oauth/authorize","token":"oauth/token","revoke":"oauth/revoke","capabilities":["sync","pairing","drafts","send"]}"#.utf8), 200)
        case "token":
            let body = String(decoding: request.httpBody ?? Data(), as: UTF8.self)
            let verifier = try XCTUnwrap(URLComponents(string: "?" + body)?.queryItems?.first {
                $0.name == "code_verifier"
            }?.value)
            XCTAssertEqual(Login.challenge(verifier), challenge)
            let pair = Wire.Tokens(device_id: "phone", access_token: String(repeating:"a", count:43),
                refresh_token: String(repeating:"b", count:43), token_type:"Bearer", expires_in:900, scope:scope)
            return (try JSONEncoder().encode(pair), 200)
        case "accounts":
            XCTAssertEqual(request.value(forHTTPHeaderField: "Authorization"), "Bearer " + String(repeating:"a", count:43))
            let sender: [String:Any] = ["id":identity, "address":address, "can_send":true]
            let item: [String:Any] = ["id":account, "scopes":["mail.read","mail.draft","mail.send"],
                                     "identities":Array(repeating:sender, count:people)]
            return (try JSONSerialization.data(withJSONObject:["items":Array(repeating:item, count:accounts)]), 200)
        case "messages": return (Data(#"{"items":[]}"#.utf8), 200)
        case "revoke": return (Data("{}".utf8), revokeFails ? 500 : 200)
        default: throw SyncError.invalid
        }
    }
}

final class BindingTests: XCTestCase {
    @MainActor
    func testDirectLoginAndExplicitUpgrade() async throws {
        let server = BindingServer()
        let inbox = server.start()
        await inbox.connect(base: String(server.base.dropLast())) { url in
            inbox.setActive(false)
            return try server.browser(url)
        }
        XCTAssertFalse(inbox.ready)
        XCTAssertNil(inbox.access)
        XCTAssertEqual(server.calls, ["mailhub","browser","token","accounts"])
        inbox.setActive(true)
        try await server.wait(inbox)
        XCTAssertEqual(inbox.access?.scopes, ["mail.read"])
        XCTAssertEqual(try server.settings.load()?.owner, server.owner)
        XCTAssertEqual(try server.settings.load()?.account, "a")
        XCTAssertNil(try server.settings.pending())
        let calls = server.calls
        await inbox.connect(base: server.base + "other/", browser: server.browser)
        XCTAssertEqual(server.calls, calls)
        server.scope = "mail.draft mail.read mail.send"
        await inbox.connect(base: server.base, scopes: ["mail.read","mail.draft","mail.send"], browser: server.browser)
        try await server.wait(inbox)
        XCTAssertEqual(inbox.access?.send, true)
        XCTAssertTrue(server.calls.contains("revoke"))
        await inbox.logout()
        let restarted = server.start()
        try await server.wait(restarted)
        XCTAssertFalse(restarted.connected)
        XCTAssertNil(restarted.access)
    }

    @MainActor
    func testAmbiguousOrMissingIdentityNeverBinds() async throws {
        for mode in ["none","two","alias","empty","multiple","bad"] {
            let server = BindingServer()
            switch mode {
            case "none": server.people = 0
            case "two": server.people = 2
            case "alias": server.identity = "alias"
            case "empty": server.accounts = 0
            case "multiple": server.accounts = 2
            default: server.address = "bad"
            }
            let inbox = server.start()
            await inbox.connect(base: server.base, browser: server.browser)
            XCTAssertNil(try server.settings.load())
            XCTAssertNil(inbox.access)
            XCTAssertNil(try server.vault.read("grant"))
            XCTAssertEqual(server.calls.last, "revoke")
            XCTAssertFalse(server.calls.contains("messages"))
        }
    }

    @MainActor
    func testFailedBindingRequiresRevokeAcrossRestart() async throws {
        let server = BindingServer()
        server.revokeFails = true
        server.accounts = 0
        await server.start().connect(base: server.base, browser: server.browser)
        let restarted = server.start()
        XCTAssertNotNil(restarted.pendingLogin)
        let calls = server.calls
        await restarted.connect(base: server.base, browser: server.browser)
        XCTAssertEqual(server.calls, calls)
        server.revokeFails = false
        await restarted.retryBindingRevoke()
        XCTAssertNil(try server.settings.pending())
        XCTAssertNil(restarted.pendingLogin)
    }

    @MainActor
    func testUpgradeRejectsMailboxSwitchAndRestartRecognizesCompletedBinding() async throws {
        let server = BindingServer()
        let inbox = server.start()
        await inbox.connect(base: server.base, browser: server.browser)
        try await server.wait(inbox)
        try server.settings.stage(PendingLogin(base: server.base, refresh: String(repeating:"b", count:43)))
        let restarted = server.start()
        try await server.wait(restarted)
        XCTAssertNil(try server.settings.pending())
        XCTAssertTrue(restarted.connected)
        server.address = "another@example.invalid"
        server.scope = "mail.draft mail.read"
        server.calls = []
        await restarted.connect(base: server.base, scopes: ["mail.read","mail.draft"], browser: server.browser)
        XCTAssertFalse(restarted.connected)
        XCTAssertNil(restarted.access)
        XCTAssertNil(try server.vault.read("grant"))
        XCTAssertEqual(try server.settings.load()?.owner, server.owner)
        XCTAssertFalse(server.calls.contains("messages"))
        XCTAssertEqual(server.calls.filter { $0 == "revoke" }.count, 2)
    }

    @MainActor
    func testLegacyOwnerMigrationAndChangedAccount() async throws {
        let server = BindingServer()
        await server.start().connect(base: server.base, browser: server.browser)
        try server.settings.save(Instance.personalSite(base: server.base, owner: server.owner))
        let inbox = server.start()
        try await server.wait(inbox)
        XCTAssertEqual(try server.settings.load()?.account, "a")
        server.account = "b"
        server.calls = []
        inbox.setActive(false)
        inbox.setActive(true)
        try await server.wait(inbox)
        XCTAssertNil(inbox.access)
        let restarted = server.start()
        try await server.wait(restarted)
        XCTAssertNil(restarted.access)
        XCTAssertFalse(server.calls.contains("messages"))
    }
}
#endif
