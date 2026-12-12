import Foundation

enum Account: String, CaseIterable, Codable {
    case personal = "个人", studio = "工作室"
}

enum Identity: String, CaseIterable, Codable {
    case reader = "reader@example.org"
    case alias = "books@example.org"
    case observer = "view@example.org"
    case studio = "team@example.net"

    var account: Account { self == .studio ? .studio : .personal }
}

struct Message: Identifiable {
    enum Remote: String {
        case present = "线上保留", removed = "线上已移除", unknown = "线上未知"
    }

    var id = UUID()
    let owner: Identity
    let sender: String
    let content: Content
    let date: String
    var attachment: String? = nil
    var stored = true
    var remote = Remote.present
    var sent = false
    var read = false
    var starred = false

    var serverID: String?
    var pinned = false

    static let samples = [
        Message(owner: .alias, sender: "shop@example.net",
                content: Content(to: Identity.alias.rawValue, subject: "取书通知",
                                 body: "预订的《海岛植物图鉴》已到店。请在周六前到二楼服务台取书。"),
                date: "2026-12-12", attachment: "取书凭条.pdf", starred: true),
        Message(owner: .studio, sender: "design@example.org",
                content: Content(to: Identity.studio.rawValue, cc: "art@example.net",
                                 subject: "冬季展览 · 会议纪要", body: "入口展板改为深蓝底，周五确认灯光方案。"),
                date: "2026-12-11", remote: .removed, read: true),
        Message(owner: .reader, sender: "club@example.net",
                content: Content(to: Identity.reader.rawValue, subject: "周末观星",
                                 body: "集合地点调整至北门，请带上手电筒。"),
                date: "2026-12-10", stored: false, remote: .unknown),
        Message(owner: .reader, sender: Identity.reader.rawValue,
                content: Content(to: "club@example.net", subject: "活动报名", body: "请留一个名额，谢谢。"),
                date: "2026-11-30", sent: true, read: true),
        Message(owner: .studio, sender: "print@example.net",
                content: Content(to: Identity.studio.rawValue, subject: "样本已寄出", body: "色卡随样本一并寄出。"),
                date: "2026-11-23", attachment: "清单.txt", read: true)
    ]

    func matches(_ term: String) -> Bool {
        term.isEmpty || [sender, content.subject, content.body].contains { $0.localizedCaseInsensitiveContains(term) }
    }
}

struct Draft: Identifiable, Equatable, Codable {
    var id = UUID()
    let source: Account?
    var identity: Identity?
    var content: Content
    var version = 1
    var account: Account? { source ?? identity?.account }
}

struct Mailbox {
    var messages = Message.samples
    var preferred = Identity.reader
    var aliasEnabled = true
    var studioDraft = true
    var studioSend = true
    private(set) var drafts: [Draft] = []
    var active: Draft?
    var notice: String?

    private(set) var locked = Set<Account>()

    mutating func restore(_ saved: [Draft]) {
        // A crash between the two mailbox writes may leave both revisions.
        for draft in saved {
            if let index = drafts.firstIndex(where: { $0.id == draft.id }) {
                if drafts[index].version < draft.version { drafts[index] = draft }
            } else {
                drafts.append(draft)
            }
        }
    }

    mutating func unlock(_ account: Account, restoring saved: [Draft]) {
        restore(saved)
        locked.remove(account)
    }

    mutating func lock(_ account: Account) {
        locked.insert(account)
        messages.removeAll { $0.owner.account == account }
        drafts.removeAll { $0.account == account || $0.identity?.account == account }
        if let active, !drafts.contains(where: { $0.id == active.id }) { self.active = nil }
    }

    func eligible(_ identity: Identity, for source: Account? = nil) -> Bool {
        guard !locked.contains(identity.account) else { return false }
        if let source, identity.account != source { return false }
        switch identity {
        case .observer: return false
        case .alias: return aliasEnabled
        case .studio: return studioDraft && studioSend
        case .reader: return true
        }
    }

    mutating func compose(_ content: Content = Content(), replyingTo owner: Identity? = nil) {
        let candidate = owner ?? preferred
        let draft = Draft(source: owner?.account, identity: eligible(candidate) ? candidate : nil, content: content)
        drafts.insert(draft, at: 0)
        if active == nil {
            active = draft
        } else {
            notice = "新邮件已放入草稿列表。当前邮件保持打开。"
        }
    }

    mutating func open(_ raw: String) {
        guard let content = Mailto.parse(raw) else {
            notice = "无法预填。请检查链接、地址和邮件头。"
            return
        }
        compose(content)
    }

    // All editor writes pass through here, including changes of identity.
    mutating func update(_ draft: Draft) {
        guard let index = drafts.firstIndex(where: { $0.id == draft.id }),
              drafts[index] != draft else { return }
        var next = draft
        next.version = drafts[index].version + 1
        drafts[index] = next
    }

    // The published mailbox is the source of the subsequent source-account
    // cleanup. Do not publish the move until the target checkpoint commits.
    @MainActor
    mutating func update(_ draft: Draft, stores: [Account: MailSync]) throws {
        guard let original = drafts.first(where: { $0.id == draft.id }) else { return }
        if original.account == draft.account {
            update(draft)
            return
        }
        guard let account = draft.account, let target = stores[account],
              let identity = draft.identity, eligible(identity, for: original.source),
              original.source == draft.source else { throw SyncError.locked }
        var proposed = self
        proposed.update(draft)
        let destination = proposed.drafts.filter { $0.account == account }
        try target.saveDrafts(destination)
        self = proposed
    }

    @MainActor
    func persistDrafts(to stores: [Account: MailSync]) -> Set<Account> {
        var failures = Set<Account>()
        for (account, sync) in stores where !locked.contains(account)
            && !sync.needsVerification && sync.cache.deniedCount == nil {
            let saved = drafts.filter { $0.account == account }
            guard saved != sync.cache.drafts else { continue }
            do { try sync.saveDrafts(saved) }
            catch { failures.insert(account) }
        }
        return failures
    }

    mutating func cancel(_ draft: Draft) {
        drafts.removeAll { $0.id == draft.id }
        active = nil
    }

    func ready(_ draft: Draft) -> Bool {
        guard let identity = draft.identity else { return false }
        return eligible(identity, for: draft.source) && draft.content.canSubmit && drafts.contains(draft)
    }

    // Consume the exact reviewed revision once. No transport or retry path.
    @discardableResult
    mutating func simulateConfirmed(_ reviewed: Draft) -> Bool {
        guard active?.id == reviewed.id, ready(reviewed), let identity = reviewed.identity else { return false }
        messages.insert(Message(owner: identity, sender: identity.rawValue, content: reviewed.content,
                                date: "本次演示", remote: .unknown, sent: true, read: true), at: 0)
        cancel(reviewed)
        notice = "模拟完成。可在归档的「已发送」中查看，没有实际投递。"
        return true
    }
}
