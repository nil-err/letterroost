import XCTest
@testable import LetterRoostCore

final class MailboxTests: XCTestCase {
    func testReadinessLink() throws {
        let fields = try XCTUnwrap(Mailto.parse(Mailto.sample))
        XCTAssertEqual(fields, Content(to: "a@example.org,b@example.org", cc: "c@example.org",
                                       bcc: "d@example.org", subject: "取书", body: "你好\r\nA+B"))
        XCTAssertTrue(fields.canSubmit)
        XCTAssertEqual(Mailto.parse("MAILTO:?to=a+b@example.org&body=x%26cc%3Dy%2520")?.body, "x&cc=y%20")
        XCTAssertEqual(Mailto.parse("mailto:")?.canSubmit, false)
    }

    func testRejectInvalidInputs() {
        for input in [
            "https://example.org", "mailto://a@example.org", "mailto:x@example.org#part",
            "mailto:?from=x@example.org", "mailto:?reply-to=x@example.org", "mailto:?send=true",
            "mailto:?subject=x%0D%0Abcc:y@example.org", "mailto:?cc=a@example.org%0a",
            "mailto:?body=%GG", "mailto:?subject=%ff", "mailto:?body=%00", "mailto:?subject=%E2%80%AE",
            "mailto:?bcc=a@example.org&BCC=b@example.org", "mailto:a@example.org?to=b@example.org",
            "mailto:?body", "mailto:?subject=abc&", "mailto:a@example.org,,b@example.org"
        ] {
            XCTAssertNil(Mailto.parse(input))
        }
        XCTAssertFalse(Content(to: "a@example.org", bcc: "bad").canSubmit)
        XCTAssertFalse(Content(to: "a@example.org", subject: "x\ny").canSubmit)
        XCTAssertFalse(Content(to: "a@-example.org").canSubmit)
    }

    func testIncomingLinkDoesNotReplaceEdits() throws {
        var box = Mailbox()
        box.preferred = .alias
        box.compose()
        var edited = try XCTUnwrap(box.active)
        edited.content.body = "保留这份草稿"
        box.update(edited)
        let before = box.messages.count
        box.open("mailto:?from=x@example.org")
        XCTAssertEqual(box.drafts.count, 1)
        box.open(Mailto.sample)
        XCTAssertEqual(box.drafts.count, 2)
        XCTAssertEqual(box.active?.id, edited.id)
        XCTAssertEqual(box.drafts.first?.identity, .alias)
        XCTAssertEqual(box.drafts.last?.content, edited.content)
        box.cancel(edited)
        XCTAssertEqual(box.drafts.count, 1)
        XCTAssertEqual(box.messages.count, before)
    }

    func testRecheckVersionAndConsumeOnlyOnce() throws {
        var box = Mailbox()
        box.open(Mailto.sample)
        let old = try XCTUnwrap(box.active)
        var changed = old
        changed.content.cc = ""
        box.update(changed)
        box.update(old)
        XCTAssertFalse(box.simulateConfirmed(old))
        let current = try XCTUnwrap(box.drafts.first)
        let before = box.messages.count
        XCTAssertTrue(box.simulateConfirmed(current))
        XCTAssertFalse(box.simulateConfirmed(current))
        XCTAssertEqual(box.messages.count, before + 1)
        XCTAssertTrue(box.messages[0].sent)
        XCTAssertTrue(box.drafts.isEmpty)
    }

    func testAuthorizationAndReplyScope() throws {
        var box = Mailbox()
        box.preferred = .alias
        box.compose(Content(to: "a@example.org"), replyingTo: .studio)
        let reply = try XCTUnwrap(box.active)
        XCTAssertEqual(reply.identity, .studio)
        XCTAssertTrue(box.ready(reply))
        box.studioSend = false
        XCTAssertFalse(box.simulateConfirmed(reply))
        box.studioSend = true
        box.studioDraft = false
        XCTAssertFalse(box.simulateConfirmed(reply))
        XCTAssertFalse(box.eligible(.reader, for: .studio))
        XCTAssertFalse(box.eligible(.observer))
        box.cancel(reply)
        box.open(Mailto.sample)
        let original = try XCTUnwrap(box.active)
        box.aliasEnabled = false
        XCTAssertFalse(box.simulateConfirmed(original))
        box.cancel(original)
        box.open(Mailto.sample)
        XCTAssertNil(box.active?.identity)
        XCTAssertFalse(box.ready(try XCTUnwrap(box.active)))
    }

    func testRemovedCopyStillSearchable() throws {
        let mail = try XCTUnwrap(Message.samples.first { $0.remote == .removed })
        XCTAssertTrue(mail.stored)
        XCTAssertTrue(mail.matches("灯光"))
        XCTAssertTrue(mail.matches("DESIGN"))
        XCTAssertTrue(mail.matches("纪要"))
        XCTAssertFalse(mail.matches("无此字样"))
    }
}
