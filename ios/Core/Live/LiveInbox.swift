#if canImport(Combine) && canImport(Security)
import Foundation
import Combine

@MainActor
final class Inbox: ObservableObject {
    @Published private(set) var device: Device?
    @Published private(set) var revoking = false
    @Published private(set) var settingsFailed = false
    private let settings: Settings
    private let transport: Device.Transport?
    @Published private(set) var pendingLogin: PendingLogin?
    private let makeVault: (Instance) -> Vault
    @Published var status = ""
    @Published var busy = false
    @Published var access: Access?
    @Published var letters: [Letter] = []
    @Published var selected: Letter?
    @Published var draft: RemoteDraft?
    @Published var subject = ""
    @Published var body = ""
    @Published var ref: DraftRef?
    @Published var reviewed = false
    @Published var options: LiveOptions?
    @Published private(set) var receipt = "收件未核实。"
    @Published var connected = false
    private var started = false

    @Published private(set) var ready = false
    private var active = false
    private var generation: UInt64 = 0

    convenience init() {
        self.init(device: nil)
        loadSettings()
    }

    init(device: Device?, settings: Settings = Settings(vault: Keychain(instance: nil)),
         transport: Device.Transport? = nil, makeVault: @escaping (Instance) -> Vault = { Keychain(instance: $0) }) {
        self.transport = transport
        self.makeVault = makeVault
        self.settings = settings
        self.device = device

        device?.onLock = { [weak self] in self?.lock() }
    }

    func loadSettings() {
        guard device == nil, !busy else { return }
        do {
            let site = try settings.load()
            if let pending = try settings.pending() {
                // A crash between writing the bound grant and clearing the marker.
                if let site, site.base == pending.base, site.account != nil,
                   let data = try makeVault(site).read("grant"),
                   try JSONDecoder().decode(Authorization.self, from: data).tokens.refresh_token == pending.refresh {
                    try settings.stage(nil)
                } else {
                    pendingLogin = pending
                }
            }
            if let site { install(site) }
            settingsFailed = false
        } catch {
            settingsFailed = true
        }
    }

    private func install(_ site: Instance) {
        ready = false
        generation &+= 1
        lock()
        status = ""
        started = false
        connected = false
        let next = Device(site, vault: makeVault(site), transport: transport)
        next.onLock = { [weak self] in self?.lock() }
        device = next
        scheduleVerification()
    }

    private func cancelBinding(_ pending: PendingLogin) async throws {
        let site = try Instance.unbound(base: pending.base)
        let client = Device(site, vault: TemporaryGrant(), transport: transport)
        try await client.revokeToken(pending.refresh)
        try settings.stage(nil)
        pendingLogin = nil
    }

    func retryBindingRevoke() async {
        guard active, ready, !busy, let pendingLogin else { return }
        busy = true
        defer { busy = false; scheduleVerification() }
        do {
            try await cancelBinding(pendingLogin)
            status = "未完成的授权已撤销。"
        } catch {
            status = "撤销未核实，请联网重试并检查网页设备列表。"
        }
    }

    func connect(base: String, scopes: Set<String> = ["mail.read"],
                 browser: (URL) async throws -> URL) async {
        guard active, ready, !busy, !settingsFailed, !revoking, pendingLogin == nil else { return }
        let previous = device
        let upgrading = scopes != ["mail.read"]
        let turn = generation
        busy = true
        status = ""
        defer {
            busy = false
            scheduleVerification()
        }
        do {
            let site = try Instance.unbound(base: base)
            if upgrading {
                guard connected, previous?.instance.base == site.base, previous?.auth != nil,
                      access != nil, !scopes.contains("mail.modify") else { throw SyncError.locked }
            } else {
                guard !connected, previous?.auth == nil, try previous?.vault.read("grant") == nil,
                      try previous?.hasPendingRevoke() != true else { throw SyncError.locked }
            }
            let probe = Device(site, vault: TemporaryGrant(), transport: transport)
            try await probe.discover()
            guard current(turn), probe.options.scopes(scopes, personal: true) == scopes else {
                throw SyncError.locked
            }
            var login = try Login(scopes: scopes)
            let response = try await browser(login.authorize(site))
            let fields = try login.exchange(response)
            // Browser presentation can deactivate the scene. No mail is published
            // until install schedules a fresh foreground check.
            if upgrading, let previous {
                revoking = true
                connected = false
                lock()
                try await previous.revoke()
                revoking = false
            }
            try await probe.issue(fields, allowed: scopes)
            guard let auth = probe.auth else { throw SyncError.locked }
            let pending = PendingLogin(base: site.base, refresh: auth.tokens.refresh_token)
            pendingLogin = pending
            try settings.stage(pending)
            let rights = try await probe.access()
            let bound = try Instance.personalSite(base: site.base, owner: rights.sender.address, account: rights.account)
            if upgrading {
                guard previous?.instance.owner == bound.owner, previous?.instance.account == bound.account else {
                    throw SyncError.locked
                }
            }
            let vault = makeVault(bound)
            let target = Device(bound, vault: vault, transport: transport)
            guard try !target.hasPendingRevoke(), try vault.read("grant") == nil else { throw SyncError.locked }
            _ = try target.reference(rights)
            try settings.save(bound)
            try vault.store(JSONEncoder().encode(auth), as: "grant")
            pendingLogin = nil
            do {
                try settings.stage(nil)
                install(bound)
            } catch {
                // Leave the matching grant and marker together for recovery.
                device = nil
                settingsFailed = true
            }
        } catch {
            if previous?.revokeNotPersisted == true {
                status = Self.persistenceWarning
            } else {
                status = revoking ? "原授权撤销未完成，请重试。" : "未能连接。请检查 HTTPS 地址、网页设备授权和唯一的本人账户。"
            }
            if let pendingLogin {
                do {
                    try await cancelBinding(pendingLogin)
                } catch {
                    status = "新授权未绑定，撤销未核实。请检查网页设备列表并重试撤销。"
                }
            }
        }
    }

    func current(_ turn: UInt64) -> Bool { active && turn == generation }

    func setActive(_ value: Bool) {
        guard active != value else { return }
        ready = false
        receipt = "收件未核实。"
        active = value
        generation &+= 1
        scheduleVerification()
    }

    // While busy, active && !ready records the pending check. The owner of
    // the in-flight operation drains it on exit, even after errors.
    private func scheduleVerification() {
        guard active, !ready, !busy else { return }
        guard device != nil else { ready = true; return }
        Task { await self.verify() }
    }

    private func lock() {
        options = nil
        receipt = "收件未核实。"
        access = nil
        letters = []
        selected = nil
        draft = nil
        subject = ""
        body = ""
        reviewed = false
        ref = nil
    }

    func expire() {
        guard let expires = device?.auth?.expires, expires <= Date(), access != nil else { return }
        lock()
        status = "访问已过期，请联网刷新权限。"
    }

    func run(_ operation: (Device, UInt64) async throws -> Void) async {
        guard !revoking, pendingLogin == nil else { return }
        await perform(checking: false, operation)
    }

    private func perform(checking: Bool, _ operation: (Device, UInt64) async throws -> Void) async {
        guard let device, active, !busy else { return }
        if checking {
            guard !ready else { return }
        } else {
            guard ready else { return }
        }
        let turn = generation
        busy = true
        defer {
            connected = device.auth != nil
            busy = false
            expire()
            if checking && current(turn) {
                // On failure only the empty shell can be made visible.
                ready = true
            }
            scheduleVerification()
        }
        status = ""
        do {
            try await operation(device, turn)
        } catch {
            guard current(turn) else { return }
            if checking { lock() }
            if device.revokeNotPersisted {
                lock()
                revoking = true
                status = Self.persistenceWarning
                return
            }
            if (try? device.hasPendingRevoke()) == true {
                lock()
                revoking = true
                status = "授权状态未核实，请先撤销设备。"
            } else if device.auth == nil {
                lock()
                status = "授权未完成或已失效，请检查 Web 设备列表后重新授权。"
            } else if let failure = error as? SyncError, failure == .locked || failure == .http(403) {
                lock()
                status = "权限或逐版确认未通过，请刷新核权后重新检查。"
            } else if let access, let pending = try? device.reference(access), pending.submitted {
                ref = pending
                status = "结果未核实，只能查询原操作。"
            } else if (error as? SyncError) == .http(412) {
                status = "版本已变化。请先保留编辑内容，再重新载入服务器版本。"
            } else {
                status = "操作未核实，请刷新核对。"
            }
            if (error as? SyncError) == .disk {
                lock()
                status = "钥匙串不可用，无法确认本机凭据状态，请在 Web 核查撤权。"
            }
        }
    }

    private static let persistenceWarning = "退出记录未保存，重启可能恢复原授权。请勿关闭应用，请立即在网页撤销设备并在此重试。"

    func logout() async {
        await perform(checking: false) { client, _ in
            revoking = true
            connected = false
            lock()
            do {
                try await client.revoke()
                revoking = false
                status = "已清除本机授权，撤销接口已应答。"
            } catch SyncError.disk {
                status = client.revokeNotPersisted ? Self.persistenceWarning : "本机钥匙串操作失败，退出未完成。请解锁后重试并在网页核查设备。"
            } catch {
                status = "撤销未核实，请联网重试并检查网页设备列表。"
            }
        }
    }

    private func verify() async {
        let previousStatus = status
        await perform(checking: true) { client, turn in
            if pendingLogin != nil { lock(); status = previousStatus; return }
            if try revoking || client.hasPendingRevoke() {
                lock()
                revoking = true
                status = client.revokeNotPersisted ? Self.persistenceWarning : "退出尚未完成，请重试撤销。"
                return
            }
            if !started {
                try client.restore()
                started = true
            }
            guard client.auth != nil else { lock(); status = previousStatus; return }
            guard let prior = access else {
                try await reload(client, turn)
                return
            }
            let fresh = try await client.access()
            guard current(turn) else { return }
            guard fresh.account == prior.account, fresh.sender.id == prior.sender.id,
                  fresh.scopes == prior.scopes, fresh.send == prior.send else { throw SyncError.locked }
            // A write may have completed while covered. Reconcile its persisted
            // reference before displaying a draft or enabling any submit action.
            let saved = try client.reference(fresh)
            if access == nil || saved != ref {
                try await reload(client, turn)
            } else {
                status = previousStatus
            }
        }
    }

    func reload(_ client: Device, _ turn: UInt64) async throws {
        lock()
        try await client.discover()
        guard current(turn) else { return }
        let rights = try await client.access()
        guard current(turn) else { return }
        if client.instance.personal, client.instance.account == nil {
            // v1 saved only base and owner. Pin the first verified account before reading mail.
            let site = try Instance.personalSite(base: client.instance.base, owner: client.instance.owner,
                                                 account: rights.account)
            try settings.save(site)
            try client.pin(site)
        }
        let rows = try await client.snapshot(rights)
        guard current(turn) else { return }
        let saved = try client.reference(rights)
        if let saved, !saved.submitted, rights.draft {
            let latest = try await client.load(saved, rights)
            guard current(turn) else { return }
            draft = latest
            subject = latest.subject
            body = latest.text
        }
        options = client.options
        access = rights
        letters = rows
        ref = saved
        status = saved?.submitted == true && saved?.terminal == nil ? "已有提交记录，请查询原操作。" : "已读取服务器快照。"
    }

    func open(_ id: String) async {
        await run { client, turn in
            guard let access else { return }
            let result = try await client.detail(id, access)
            guard current(turn) else { return }
            selected = result
        }
    }

    func mark(_ row: Letter) async {
        await run { client, turn in
            guard let access else { return }
            let change = try await client.mark(row, access)
            guard current(turn) else { return }
            if let index = letters.firstIndex(where: { $0.id == row.id }) { letters[index] = change }
            selected = nil
            status = "服务器已更新已读标记。"
        }
    }

    var unchanged: Bool {
        guard let draft else { return false }
        return subject.utf8.elementsEqual(draft.subject.utf8) && body.utf8.elementsEqual(draft.text.utf8)
    }

    func save(testLetter: Bool = false) async {
        await run { client, turn in
            guard let access else { return }
            reviewed = false
            let result = try await client.save(access, previous: draft, subject: subject, text: body, testLetter: testLetter)
            guard current(turn) else { return }
            draft = result
            body = result.text
            ref = try client.reference(access)
            status = "服务器已保存草稿。"
        }
    }

    func send() async {
        await run { client, turn in
            guard let access, let draft, unchanged, reviewed else { return }
            reviewed = false
            try await client.submit(draft, access)
            guard current(turn) else { return }
            ref = try client.reference(access)
            status = "已受理，请查询操作结果。"
        }
    }

    func lookup() async {
        await run { client, turn in
            guard let access else { return }
            let state = try await client.lookup(access)
            guard current(turn) else { return }
            ref = try client.reference(access)
            switch state {
            case "sent": status = "服务端报告 sent，未验证实际投递或收件。"
            case "failed": status = "服务端报告 failed。"
            case "queued", "sending": status = "仍在处理，请稍后再查。"
            default: status = "结果不明，请人工核对，禁止重发。"
            }
        }
    }

    func checkReceipt() async {
        var failed = false
        await run { client, turn in
            receipt = "收件未核实。"
            guard let access, let ref else { return }
            do {
                let matched = try await client.received(ref, access)
                guard current(turn), self.access != nil, self.ref == ref else { return }
                receipt = matched ? "已收 · 本次测试信已在上游 INBOX 核实。" : "未找到唯一匹配，收件未核实。"
            } catch {
                failed = current(turn)
                throw error
            }
        }
        if failed { status = "收件未核实。" + status }
    }

    func reset() async {
        await run { client, _ in
            guard let access else { return }
            try client.newDraft(access)
            receipt = "收件未核实。"
            ref = nil
            draft = nil
            subject = ""
            body = ""
            reviewed = false
        }
    }
}
#endif
