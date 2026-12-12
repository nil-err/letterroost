import SwiftUI

@MainActor
final class SyncModel: ObservableObject {
    @Published var box = Mailbox() {
        didSet {
            guard box.drafts != oldValue.drafts else { return }
            for account in box.persistDrafts(to: stores) {
                status[account] = "草稿保存失败"
            }
        }
    }
    @Published var status: [Account: String] = [:]
    @Published var refreshing = false
    private(set) var stores: [Account: MailSync] = [:]

    init() {
        box.messages = []
        for account in Account.allCases {
            do {
                let client = try Client(port: 18761, account: account == .personal ? "a1" : "a2", grant: "demo")
                let sync = try MailSync(root: URL.applicationSupportDirectory, client: client)
                stores[account] = sync
                if !sync.needsVerification { box.restore(sync.cache.drafts) }
                publish(account, sync)
            } catch {
                box.lock(account)
                status[account] = "本机缓存不可用"
            }
        }
    }

    private func publish(_ account: Account, _ sync: MailSync) {
        if sync.needsVerification {
            box.lock(account)
            status[account] = sync.requiresAuthorization ? "需重新授权，原数据已锁定" : "需联网复核读取权限"
            return
        }
        let cache = sync.cache
        if let count = cache.deniedCount {
            box.lock(account)
            status[account] = "已锁定 · 未提交标记 \(count) 条" + (sync.cleanupPending ? " · 等待清理" : "")
            return
        }
        if box.locked.contains(account) { box.unlock(account, restoring: cache.drafts) }
        let previous = box.messages.filter { $0.owner.account == account }
        box.messages.removeAll { $0.owner.account == account && $0.serverID != nil }
        for item in cache.visible {
            let owner: Identity = account == .studio ? .studio : .reader
            let content = Content(to: item.to?.joined(separator: ",") ?? "",
                                  cc: item.cc?.joined(separator: ",") ?? "",
                                  subject: item.subject, body: item.text ?? "")
            let id = previous.first { $0.serverID == item.id }?.id ?? UUID()
            let sent = item.folder_ids.contains { cache.folders[$0]?.kind == "sent" }
            box.messages.append(Message(id: id, owner: owner, sender: item.from, content: content,
                                        date: String(item.received_at.prefix(10)),
                                        attachment: item.attachments?.first?.name,
                                        stored: item.archive_state == "stored",
                                        remote: item.remote_state == "removed" ? .removed :
                                            (item.remote_state == "present" ? .present : .unknown),
                                        sent: sent, read: item.read, starred: item.starred,
                                        serverID: item.id, pinned: cache.pins.contains(item.id)))
        }
        box.messages.sort { $0.date > $1.date }
    }

    func update(_ draft: Draft) {
        do { try box.update(draft, stores: stores) }
        catch { box.notice = "目标邮箱未保存，已保留原稿和原发件身份。" }
    }

    func refresh() async {
        guard !refreshing else { return }
        refreshing = true
        defer { refreshing = false }
        for (account, sync) in stores where !box.locked.contains(account) || sync.needsVerification {
            do {
                try await sync.synchronize { self.publish(account, sync) }
                status[account] = sync.cache.writable ? "已同步" : "只读"
            } catch SyncError.http(412) {
                status[account] = "版本变化，刷新后再提交"
            } catch {
                status[account] = "同步未完成，保留本机进度"
            }
            publish(account, sync)
        }
    }

    func edit(_ account: Account, _ operation: (MailSync) throws -> Void) {
        guard let sync = stores[account] else { return }
        do { try operation(sync) }
        catch { box.notice = "操作未保存，请检查权限、存储或等待同步结束。" }
        publish(account, sync)
    }

    func maintain() {
        for (account, sync) in stores where !box.locked.contains(account) || sync.cleanupPending {
            do { try sync.maintain() }
            catch { status[account] = "本机缓存维护失败" }
            publish(account, sync)
        }
    }
}
