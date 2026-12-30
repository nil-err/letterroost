import Foundation
import XCTest

final class CorePoliciesTests: XCTestCase {
    private var tempDir: URL!

    override func setUpWithError() throws {
        tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("lr-policy-tests-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: tempDir)
    }

    // MARK: - Work Email Cache Redaction & LRU Limits

    func testWorkEmailSnippetsAndAllBodiesNeverPersistToDiskCache() async throws {
        let cache = MailCacheStore(baseDirectory: tempDir)
        let scope = SessionScope(origin: "https://mail.example.org", subjectId: "alice", sessionId: "ses_1", sessionGen: 1)

        let personalMail = MailItem(
            id: "m_personal",
            accountId: "acc_p",
            accountSensitivity: "personal",
            subject: "Personal Note",
            snippet: "Personal summary stays cached",
            textBody: "Full personal body MUST NOT cache",
            sanitizedHtml: "<p>Full HTML MUST NOT cache</p>"
        )
        let workMail = MailItem(
            id: "m_work",
            accountId: "acc_w",
            accountSensitivity: "work",
            subject: "Confidential Q4",
            snippet: "TOP SECRET WORK SUMMARY",
            textBody: "Work body MUST NOT cache",
            sanitizedHtml: "<p>Work HTML MUST NOT cache</p>"
        )
        let unknownSensitivityMail = MailItem(
            id: "m_unknown",
            accountId: "acc_u",
            accountSensitivity: nil,
            subject: "Unknown Sensitivity",
            snippet: "Must fail-closed and strip snippet"
        )

        await cache.saveBucket(
            filter: MailFilter(),
            rows: [personalMail, workMail, unknownSensitivityMail],
            total: 3,
            workAccountIDs: ["acc_w"],
            scope: scope
        )

        let loadedOpt = await cache.loadBucket(filter: MailFilter(), scope: scope)
        let loaded = try XCTUnwrap(loadedOpt)
        let byID = Dictionary(uniqueKeysWithValues: loaded.rows.map { ($0.id, $0) })

        XCTAssertEqual(byID["m_personal"]?.snippet, "Personal summary stays cached")
        XCTAssertNil(byID["m_personal"]?.textBody)
        XCTAssertNil(byID["m_personal"]?.sanitizedHtml)

        // Work email & unknown sensitivity email MUST have empty snippets and nil bodies on disk!
        XCTAssertEqual(byID["m_work"]?.snippet, "")
        XCTAssertNil(byID["m_work"]?.textBody)
        XCTAssertNil(byID["m_work"]?.sanitizedHtml)
        XCTAssertEqual(byID["m_unknown"]?.snippet, "")

        // Also assert raw file bytes on disk do NOT contain the work snippet or bodies!
        for raw in try readAllJSONFiles(under: tempDir) {
            XCTAssertFalse(raw.contains("TOP SECRET WORK SUMMARY"))
            XCTAssertFalse(raw.contains("Full personal body MUST NOT cache"))
            XCTAssertFalse(raw.contains("Work HTML MUST NOT cache"))
        }
    }

    private func readAllJSONFiles(under dir: URL) throws -> [String] {
        var contents: [String] = []
        guard let enumerator = FileManager.default.enumerator(at: dir, includingPropertiesForKeys: nil) else {
            return contents
        }
        while let item = enumerator.nextObject() as? URL {
            if item.pathExtension == "json" {
                contents.append(try String(contentsOf: item, encoding: .utf8))
            }
        }
        return contents
    }

    func testLocalContactIndexCapRankingAndClearOnLogout() async {
        let index = LocalContactIndex(baseDirectory: tempDir)
        let scopeA = SessionScope(origin: "https://mail.example.org", subjectId: "alice", sessionId: "ses_a", sessionGen: 1)
        let scopeB = SessionScope(origin: "https://mail.example.org", subjectId: "bob", sessionId: "ses_b", sessionGen: 2)

        let base = Date(timeIntervalSince1970: 1_700_000_000)
        var bulk: [MailAddress] = []
        for i in 0..<520 {
            bulk.append(MailAddress(address: "user\(i)@example.org", name: "User \(i)"))
        }
        _ = await index.ingest(addresses: bulk, scope: scopeA, now: base)
        let countA = await index.count(scope: scopeA)
        XCTAssertEqual(countA, LocalContactIndex.maxEntries)

        // Add high-frequency match
        _ = await index.ingest(addresses: [MailAddress(address: "alice.chen@example.org", name: "Alice Chen")], scope: scopeA, now: base.addingTimeInterval(100))
        _ = await index.ingest(addresses: [MailAddress(address: "alice.chen@example.org", name: "Alice Chen")], scope: scopeA, now: base.addingTimeInterval(200))

        let suggestions = await index.suggest(query: "ali", excluding: [], scope: scopeA, limit: 5)
        XCTAssertEqual(suggestions.first?.address, "alice.chen@example.org")

        // Isolated from scopeB
        let bobSuggestions = await index.suggest(query: "ali", excluding: [], scope: scopeB, limit: 5)
        XCTAssertTrue(bobSuggestions.isEmpty)

        // Cleared on partition clear (logout)
        await index.clearPartition(origin: scopeA.origin, subjectId: scopeA.subjectId)
        let afterClear = await index.count(scope: scopeA)
        XCTAssertEqual(afterClear, 0)
    }

    func testCacheLRUBucketLimitAndNonCacheableFilters() async throws {
        let cache = MailCacheStore(baseDirectory: tempDir)
        let scope = SessionScope(origin: "https://mail.example.org", subjectId: "alice", sessionId: "ses_1", sessionGen: 1)

        // Drafts and search filters must never be cached
        await cache.saveBucket(filter: MailFilter(box: .drafts), rows: [], total: 0, workAccountIDs: [], scope: scope)
        await cache.saveBucket(filter: MailFilter(search: "invoice"), rows: [], total: 0, workAccountIDs: [], scope: scope)
        let initialCount = await cache.bucketCount(origin: scope.origin, subjectId: scope.subjectId)
        XCTAssertEqual(initialCount, 0)

        // Write 15 distinct folder buckets; LRU must cap at 12
        let baseDate = Date(timeIntervalSince1970: 1_700_000_000)
        for idx in 0..<15 {
            let filter = MailFilter(box: .folder("Folder/\(idx)"))
            let row = MailItem(id: "m_\(idx)", accountId: "a1", accountSensitivity: "personal", subject: "S\(idx)")
            await cache.saveBucket(
                filter: filter,
                rows: [row],
                total: 1,
                workAccountIDs: [],
                scope: scope,
                now: baseDate.addingTimeInterval(TimeInterval(idx * 60))
            )
        }
        let finalCount = await cache.bucketCount(origin: scope.origin, subjectId: scope.subjectId)
        XCTAssertEqual(finalCount, MailCacheStore.maxBuckets)
    }

    // MARK: - QuickLook Temporary Directory Isolation & Cleanup

    func testQuickLookTempStorePermissionsSanitizationAndCleanup() throws {
        let ql = QuickLookTempStore(temporaryDirectory: tempDir)
        let url1 = try ql.writeAttachment(
            viewerSessionID: "viewer-1",
            attachmentID: "att-1",
            filename: "../../secret/report.pdf",
            data: Data("PDFDATA".utf8)
        )
        let url2 = try ql.writeAttachment(
            viewerSessionID: "viewer-2",
            attachmentID: "att-2",
            filename: ".hidden",
            data: Data("OTHER".utf8)
        )

        // Path traversal sanitized, file stays under lr-quicklook root, mode 0600
        XCTAssertTrue(url1.path.hasPrefix(ql.rootURL.path))
        XCTAssertEqual(url1.lastPathComponent, "report.pdf")
        XCTAssertEqual(url2.lastPathComponent, "attachment.bin")

        let attrs = try FileManager.default.attributesOfItem(atPath: url1.path)
        let posix = (attrs[.posixPermissions] as? NSNumber)?.intValue ?? 0
        XCTAssertEqual(posix & 0o777, 0o600)

        // Single-session cleanup deletes viewer-1 immediately while keeping viewer-2
        ql.cleanupViewerSession("viewer-1")
        XCTAssertFalse(FileManager.default.fileExists(atPath: url1.path))
        XCTAssertTrue(FileManager.default.fileExists(atPath: url2.path))

        // Full cleanup sweeps everything
        ql.cleanupAll()
        XCTAssertFalse(FileManager.default.fileExists(atPath: ql.rootURL.path))
    }

    // MARK: - `lr-inline://` Policy & Size/Count Budget Enforcement

    func testInlineImageRewriteValidationAndBudgetLimits() {
        let safeAtt = MailItem.Attachment(id: "att1", filename: "logo.png", size: 1024, contentType: "image/png", isInline: true)
        let svgAtt = MailItem.Attachment(id: "att2", filename: "evil.svg", size: 512, contentType: "image/svg+xml", isInline: true)
        let hugeAtt = MailItem.Attachment(id: "att3", filename: "big.jpg", size: 6 * 1024 * 1024, contentType: "image/jpeg", isInline: true)

        let mail = MailItem(
            id: "msg_1",
            accountId: "a1",
            attachments: [safeAtt, svgAtt, hugeAtt]
        )

        let rawHTML = """
        <img src="./api/messages/msg_1/attachments/att1?inline=1">
        <img src="./api/messages/msg_1/attachments/att2?inline=1">
        <img src="./api/messages/msg_1/attachments/att3?inline=1">
        """
        let rewritten = InlineImagePolicy.rewriteInlineImageSources(in: rawHTML, for: mail)
        XCTAssertTrue(rewritten.contains("lr-inline://message/msg_1/attachment/att1"))
        XCTAssertFalse(rewritten.contains("att2"))
        XCTAssertFalse(rewritten.contains("att3"))

        // URL validation allows matching msg_1/att1, blocks mismatched msgID and blocked MIME
        let okURL = URL(string: "lr-inline://message/msg_1/attachment/att1")!
        XCTAssertNotNil(InlineImagePolicy.validateRequest(url: okURL, expectedMessageID: "msg_1", attachments: [safeAtt, svgAtt]))
        XCTAssertNil(InlineImagePolicy.validateRequest(url: okURL, expectedMessageID: "msg_other", attachments: [safeAtt]))
        let svgURL = URL(string: "lr-inline://message/msg_1/attachment/att2")!
        XCTAssertNil(InlineImagePolicy.validateRequest(url: svgURL, expectedMessageID: "msg_1", attachments: [safeAtt, svgAtt]))

        // Cumulative 8 MiB and 5 MiB single-image budget enforcement
        let budget = InlineImageBudget()
        let fourMiB = Data(repeating: 0xAA, count: 4 * 1024 * 1024)
        let sixMiB = Data(repeating: 0xBB, count: 6 * 1024 * 1024)
        XCTAssertFalse(budget.commit(attachmentID: "huge", data: sixMiB, mimeType: "image/jpeg"))
        XCTAssertTrue(budget.commit(attachmentID: "img1", data: fourMiB, mimeType: "image/png"))
        XCTAssertTrue(budget.commit(attachmentID: "img2", data: fourMiB, mimeType: "image/png"))
        // 3rd image pushes over 8 MiB cap -> rejected
        XCTAssertFalse(budget.commit(attachmentID: "img3", data: Data([1, 2, 3]), mimeType: "image/png"))

        // Max 24-image count cap enforcement
        let countBudget = InlineImageBudget()
        let tiny = Data([1, 2, 3, 4])
        for i in 0..<24 {
            XCTAssertTrue(countBudget.commit(attachmentID: "c\(i)", data: tiny, mimeType: "image/png"))
        }
        XCTAssertFalse(countBudget.commit(attachmentID: "c24", data: tiny, mimeType: "image/png"))

        // Reading paper HTML wrapper enforces light-only & strict CSP
        let wrapped = HTMLTemplateBuilder.wrapLightReadingPaper(body: "<p>Hi</p>", allowInlineScheme: true, allowRemoteImages: false)
        XCTAssertTrue(wrapped.contains("color-scheme: light only"))
        XCTAssertTrue(wrapped.contains("background: #ffffff !important"))
        XCTAssertTrue(wrapped.contains("img-src data: lr-inline:"))
        XCTAssertFalse(wrapped.contains("https:"))
    }

    // MARK: - Recipient Token Parsing & HTML-to-PlainText

    func testRecipientParserQuoteAwareAndValidation() {
        let input = "\"Chen, Li\" <li@example.org>, bob@example.org; 张三 <zs@example.org>，invalid-address"
        let tokens = RecipientParser.parseList(input)
        XCTAssertEqual(tokens.count, 4)

        XCTAssertEqual(tokens[0].displayName, "Chen, Li")
        XCTAssertEqual(tokens[0].address, "li@example.org")
        XCTAssertTrue(tokens[0].isValid)

        XCTAssertNil(tokens[1].displayName)
        XCTAssertEqual(tokens[1].address, "bob@example.org")
        XCTAssertTrue(tokens[1].isValid)

        XCTAssertEqual(tokens[2].displayName, "张三")
        XCTAssertEqual(tokens[2].address, "zs@example.org")
        XCTAssertTrue(tokens[2].isValid)

        XCTAssertFalse(tokens[3].isValid)
    }

    func testHTMLToPlainTextStripsScriptsAndDecodesEntities() {
        let html = """
        <html><head><style>body{color:red;}</style><script>alert(1)</script></head>
        <body><p>Hello &amp; welcome!</p><p>Line 2<br/>Line &lt;3&gt; &#65;</p></body></html>
        """
        let plain = HTMLToPlainText.convert(html)
        XCTAssertFalse(plain.contains("alert"))
        XCTAssertFalse(plain.contains("color:red"))
        XCTAssertTrue(plain.contains("Hello & welcome!"))
        XCTAssertTrue(plain.contains("Line <3> A"))
    }

    // MARK: - Compose Security Invariants

    func testComposeSecurityFailClosedSensitivityAndCustomFrom() throws {
        let personal = ComposeAccount(
            id: "a1",
            name: "Personal",
            email: "me@example.org",
            sensitivity: "personal",
            allow_custom_from: true,
            allowed_from_domains: ["alias.example.org"]
        )
        let work = ComposeAccount(id: "a2", name: "Work", email: "work@example.com", sensitivity: "work")
        let unknown = ComposeAccount(id: "a3", name: "Unknown", email: "u@example.net", sensitivity: nil)

        XCTAssertTrue(personal.allowsSenderAddress("me@example.org"))
        XCTAssertTrue(personal.allowsSenderAddress("news@alias.example.org"))
        XCTAssertFalse(personal.allowsSenderAddress("spoof@other.example.org"))
        XCTAssertFalse(work.allowsSenderAddress("other@example.com"))

        XCTAssertEqual(ComposeSecurity.resolveLiveSensitivity(accountID: "a1", accounts: [personal, work, unknown], draft: nil), "personal")
        XCTAssertEqual(ComposeSecurity.resolveLiveSensitivity(accountID: "a2", accounts: [personal, work, unknown], draft: nil), "work")
        XCTAssertNil(ComposeSecurity.resolveLiveSensitivity(accountID: "a3", accounts: [personal, work, unknown], draft: nil))
        XCTAssertNil(ComposeSecurity.resolveLiveSensitivity(accountID: "missing", accounts: [personal], draft: nil))

        // Draft reporting work overrides personal account (fail-closed!)
        let workDraft = ComposeDraft(id: "d1", account_id: "a1", account_sensitivity: "work")
        XCTAssertEqual(ComposeSecurity.resolveLiveSensitivity(accountID: "a1", accounts: [personal], draft: workDraft), "work")

        // Rich draft plain-text conversion payload explicitly clears html_body
        let fields = ComposeFields(account: "a1", from: "me@example.org", to: "bob@example.org", subject: "Sub", text: "Plain", forceClearHTML: true)
        let data = try fields.payload(original: nil)
        let json = try XCTUnwrap(try JSONSerialization.jsonObject(with: data) as? [String: Any])
        XCTAssertEqual(json["html_body"] as? String, "")
        XCTAssertEqual(ComposeSecurity.idempotencyKey(forDraftID: "d42"), "ios-draft-d42")
    }

    // MARK: - Privacy Mask (`.background`-only), App Lock, SiteURL, FNV-1a & Filter Query

    func testPrivacyMaskNeverTriggersOnInactiveAndAppLockTimeouts() {
        XCTAssertFalse(PrivacyMaskEvaluator.shouldObscureIOS(privacyMaskEnabled: true, scenePhase: .active))
        XCTAssertFalse(PrivacyMaskEvaluator.shouldObscureIOS(privacyMaskEnabled: true, scenePhase: .inactive))
        XCTAssertTrue(PrivacyMaskEvaluator.shouldObscureIOS(privacyMaskEnabled: true, scenePhase: .background))
        XCTAssertFalse(PrivacyMaskEvaluator.shouldObscureIOS(privacyMaskEnabled: false, scenePhase: .background))

        XCTAssertFalse(PrivacyMaskEvaluator.shouldObscureMacOS(privacyMaskEnabled: true, isApplicationHidden: false))
        XCTAssertTrue(PrivacyMaskEvaluator.shouldObscureMacOS(privacyMaskEnabled: true, isApplicationHidden: true))
        XCTAssertFalse(PrivacyMaskEvaluator.shouldObscureMacOS(privacyMaskEnabled: false, isApplicationHidden: true))

        let t0 = Date(timeIntervalSince1970: 1_700_000_000)
        XCTAssertTrue(AppLockEvaluator.shouldRequireUnlock(biometricLockEnabled: true, isAuthenticated: true, timeout: .immediate, backgroundedAt: t0, now: t0.addingTimeInterval(1)))
        XCTAssertFalse(AppLockEvaluator.shouldRequireUnlock(biometricLockEnabled: true, isAuthenticated: true, timeout: .oneMinute, backgroundedAt: t0, now: t0.addingTimeInterval(30)))
        XCTAssertTrue(AppLockEvaluator.shouldRequireUnlock(biometricLockEnabled: true, isAuthenticated: true, timeout: .oneMinute, backgroundedAt: t0, now: t0.addingTimeInterval(61)))
    }

    func testSiteURLValidationAndMailFilterParameters() throws {
        XCTAssertThrowsError(try SiteURL("http://mail.example.org"))
        XCTAssertThrowsError(try SiteURL("https://user:pass@mail.example.org"))
        XCTAssertThrowsError(try SiteURL("https://mail.example.org/../escape"))

        let site = try SiteURL("mail.example.org:443/mail")
        XCTAssertEqual(site.origin, "https://mail.example.org")
        XCTAssertEqual(site.base.absoluteString, "https://mail.example.org/mail/")
        let apiURL = try site.api("/api/messages?unread_only=1")
        XCTAssertEqual(apiURL.absoluteString, "https://mail.example.org/mail/api/messages?unread_only=1")

        let filter = MailFilter(account: "acc1", box: .inbox, search: "receipt", unreadOnly: true, attachmentsOnly: true)
        let path = filter.path(offset: 40)
        XCTAssertTrue(path.contains("view=inbox"))
        XCTAssertTrue(path.contains("account_id=acc1"))
        XCTAssertTrue(path.contains("unread_only=1"))
        XCTAssertTrue(path.contains("has_attachment=true"))
        XCTAssertTrue(path.contains("q=receipt"))
        XCTAssertTrue(path.contains("offset=40"))
    }

    func testAvatarHashAndDateFormattingDeterminism() {
        XCTAssertEqual(AvatarHash.paletteIndex(for: "Alice@Example.org"), AvatarHash.paletteIndex(for: "  alice@example.org  "))
        XCTAssertEqual(AvatarHash.initials(for: "Alice Chen"), "AC")
        XCTAssertEqual(AvatarHash.initials(for: "致 张三"), "张")
        XCTAssertEqual(AvatarHash.initials(for: "\"Bob\""), "B")

        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = TimeZone(secondsFromGMT: 0)!
        let now = RFC3339Date.parse("2026-12-30T14:30:00Z")!
        let today = RFC3339Date.parse("2026-12-30T09:05:00Z")!
        let yesterday = RFC3339Date.parse("2026-12-29T18:00:00Z")!
        let earlierSameYear = RFC3339Date.parse("2026-05-04T12:00:00Z")!
        let priorYear = RFC3339Date.parse("2025-11-02T12:00:00Z")!

        XCTAssertEqual(MailDateFormatting.listDate(today, now: now, calendar: cal), "09:05")
        XCTAssertEqual(MailDateFormatting.listDate(yesterday, now: now, calendar: cal), "昨天")
        XCTAssertEqual(MailDateFormatting.listDate(earlierSameYear, now: now, calendar: cal), "5月4日")
        XCTAssertEqual(MailDateFormatting.listDate(priorYear, now: now, calendar: cal), "2025/11/2")
    }

    // MARK: - Sparkle 2 Configuration Validation

    func testSparkleUpdateConfigurationValidation() {
        let validKey = Data(repeating: 0x42, count: 32).base64EncodedString()
        let shortKey = Data(repeating: 0x42, count: 16).base64EncodedString()

        let valid = SparkleUpdateConfiguration.validate(
            feedURLString: "  https://updates.letterroost.test/releases/appcast.xml  ",
            publicEDKeyString: " \(validKey) "
        )
        XCTAssertEqual(valid?.feedURL.absoluteString, "https://updates.letterroost.test/releases/appcast.xml")
        XCTAssertEqual(valid?.publicEDKey, validKey)

        // Community / unconfigured builds leave both empty or unexpanded -> nil (updater stays disabled)
        XCTAssertNil(SparkleUpdateConfiguration.validate(feedURLString: nil, publicEDKeyString: nil))
        XCTAssertNil(SparkleUpdateConfiguration.validate(feedURLString: "", publicEDKeyString: validKey))
        XCTAssertNil(SparkleUpdateConfiguration.validate(feedURLString: "$(LETTERROOST_SU_FEED_URL)", publicEDKeyString: validKey))
        XCTAssertNil(SparkleUpdateConfiguration.validate(feedURLString: "https://updates.letterroost.test/appcast.xml", publicEDKeyString: "$(LETTERROOST_SU_PUBLIC_ED_KEY)"))

        // Reject insecure HTTP, userinfo, placeholder hosts, and malformed/wrong-length Ed25519 keys
        XCTAssertNil(SparkleUpdateConfiguration.validate(feedURLString: "http://updates.letterroost.test/appcast.xml", publicEDKeyString: validKey))
        XCTAssertNil(SparkleUpdateConfiguration.validate(feedURLString: "https://user:pass@updates.letterroost.test/appcast.xml", publicEDKeyString: validKey))
        XCTAssertNil(SparkleUpdateConfiguration.validate(feedURLString: "https://example.com/releases/appcast.xml", publicEDKeyString: validKey))
        XCTAssertNil(SparkleUpdateConfiguration.validate(feedURLString: "https://releases.example.org/appcast.xml", publicEDKeyString: validKey))
        XCTAssertNil(SparkleUpdateConfiguration.validate(feedURLString: "https://updates.invalid/appcast.xml", publicEDKeyString: validKey))
        XCTAssertNil(SparkleUpdateConfiguration.validate(feedURLString: "https://updates.letterroost.test/appcast.xml", publicEDKeyString: shortKey))
        XCTAssertNil(SparkleUpdateConfiguration.validate(feedURLString: "https://updates.letterroost.test/appcast.xml", publicEDKeyString: "not-valid-base64!!!"))
    }
}
