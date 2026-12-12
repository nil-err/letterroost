#if canImport(CryptoKit) && canImport(Security)
import Foundation
import CryptoKit

struct Reader: Decodable {
    struct Sender: Decodable {
        let id, address: String
        let can_send: Bool
    }
    let id: String
    let identities: [Sender]
    let scopes: [String]
}

struct Access {
    let account: String
    let sender: Reader.Sender
    let scopes: Set<String>
    var modify: Bool { scopes.contains("mail.modify") }
    var draft: Bool { scopes.contains("mail.draft") }
    var send: Bool { draft && sender.can_send && scopes.contains("mail.send") }
}

struct RemoteDraft: Decodable, Equatable {
    struct Attachment: Decodable, Equatable {}
    let id, account_id, identity_id, subject, text, state: String
    let version: Int
    let to, cc, bcc: [String]
    let attachments: [Attachment]
    let source_message_id, mode: String?

    func check(_ access: Access) throws {
        guard Wire.valid(id), version > 0, account_id == access.account, identity_id == access.sender.id,
              state == "draft", to == [access.sender.address], cc.isEmpty, bcc.isEmpty,
              attachments.isEmpty, source_message_id == nil, mode == nil,
              !subject.contains(where: { $0.isNewline || $0 == "\0" }) else { throw SyncError.invalid }
    }
}

struct DraftRef: Codable, Equatable {
    let id: String
    let version: Int
    var submitted = false
    var operation: String?
    var terminal: String?
    var identity: String?
    var fingerprint: Data?

    // Length boundaries are JSON array boundaries. Normalize transport CRLF
    // only. Never persist the test text, random marker or subject.
    func digest(_ access: Access, subject: String, text: String) throws -> Data {
        let fields = [access.account, access.sender.id, access.sender.address, id, String(version),
                      subject, text.replacingOccurrences(of: "\r\n", with: "\n")]
        return Data(SHA256.hash(data: try JSONEncoder().encode(fields)))
    }
}

struct Delivery: Decodable {
    let id, draft_id, state: String
    let version: Int

    func check(_ ref: DraftRef) throws {
        guard Wire.valid(id), draft_id == ref.id, version == ref.version,
              ref.operation == nil || ref.operation == id else { throw SyncError.invalid }
    }
}

extension Device {
    func access() async throws -> Access {
        let accounts: Items<Reader> = try await api("accounts")
        guard accounts.items.count == 1, let reader = accounts.items.first, Wire.valid(reader.id),
              let pair = auth?.tokens else { throw SyncError.locked }
        if instance.personal {
            guard reader.identities.count == 1, reader.identities.first?.id == "self",
                  instance.account == nil || instance.account == reader.id else { throw SyncError.locked }
        }
        let matches = reader.identities.filter { instance.owner.isEmpty || $0.address == instance.owner }
        guard matches.count == 1, let sender = matches.first, Wire.valid(sender.id),
              reader.identities.filter({ $0.id == sender.id }).count == 1 else { throw SyncError.locked }
        if instance.personal {
            _ = try Instance(base: instance.base, owner: sender.address, personal: true)
        }
        var scopes = pair.scopes.intersection(reader.scopes)
        guard scopes.contains("mail.read") else { throw SyncError.locked }
        if instance.personal { scopes.remove("mail.modify") }
        if !capabilities.contains("drafts") { scopes.remove("mail.draft") }
        if !capabilities.contains("send") { scopes.remove("mail.send") }
        return Access(account: reader.id, sender: sender, scopes: scopes)
    }

    func snapshot(_ access: Access) async throws -> [Letter] {
        try await pages(access, inboxOnly: false)
    }

    private func pages(_ access: Access, inboxOnly: Bool) async throws -> [Letter] {
        var query = ["account_id":access.account, "limit":"50"]
        if inboxOnly { query["folder_id"] = "inbox" }
        var seen = Set<String>(), ids = Set<String>()
        var rows: [Letter] = []
        while true {
            let page: Snapshot = try await api("messages", query: query)
            for row in page.items {
                guard row.account_id == access.account, Wire.valid(row.id), row.version > 0,
                      ids.insert(row.id).inserted else { throw SyncError.invalid }
                rows.append(row)
            }
            guard let next = page.next_page, !next.isEmpty else { return rows }
            guard Wire.valid(next), seen.insert(next).inserted else { throw SyncError.invalid }
            query["page"] = next
        }
    }

    func received(_ ref: DraftRef, _ access: Access) async throws -> Bool {
        guard instance.personal, access.send, access.scopes.contains("mail.read"),
              access.sender.address == instance.owner, ref.identity == access.sender.id,
              ref.submitted, ref.terminal == "sent", ref.operation != nil,
              let expected = ref.fingerprint, try reference(access) == ref else { throw SyncError.locked }

        try await discover()
        guard options.upstream else { throw SyncError.locked }
        let fresh = try await self.access()
        guard fresh.send, fresh.account == access.account, fresh.sender.id == access.sender.id else {
            throw SyncError.locked
        }
        let rows = try await pages(fresh, inboxOnly: true)
        var matches = 0
        for row in rows {
            guard row.folder_ids.contains("inbox"), !row.folder_ids.contains("sent"),
                  row.from == instance.owner else { continue }
            let message = try await detail(row.id, fresh)
            // Detail alone has local folder metadata. Membership must come
            // from the explicit upstream query above.
            guard message.version == row.version, !message.folder_ids.contains("sent"),
                  message.from == instance.owner, message.to == [instance.owner],
                  message.cc?.isEmpty == true, message.attachments?.isEmpty == true,
                  message.subject.utf8.elementsEqual(row.subject.utf8), let text = message.text,
                  try ref.digest(fresh, subject: message.subject, text: text) == expected else { continue }
            matches += 1
        }
        let finalAccess = try await self.access()
        guard finalAccess.send, finalAccess.account == access.account,
              finalAccess.sender.id == access.sender.id, try reference(access) == ref else {
            throw SyncError.locked
        }
        return matches == 1
    }

    func detail(_ id: String, _ access: Access) async throws -> Letter {
        guard Wire.valid(id) else { throw SyncError.invalid }
        let row: Letter = try await api("messages/" + id)
        guard row.id == id, row.account_id == access.account, row.version > 0 else { throw SyncError.invalid }
        return row
    }

    func mark(_ row: Letter, _ access: Access) async throws -> Letter {
        guard !instance.personal, access.modify, row.account_id == access.account, Wire.valid(row.id) else { throw SyncError.locked }
        let changed: Letter = try await api("messages/\(row.id)/flags", method: "PATCH",
            body: JSONEncoder().encode(["read": !row.read]), version: row.version)
        guard changed.id == row.id, changed.account_id == row.account_id, changed.version > row.version,
              changed.read != row.read else { throw SyncError.invalid }
        return changed
    }

    // Only opaque references survive logout. A new grant must independently authorize
    // the same account and owner before any draft or operation can be fetched.
    func reference(_ access: Access) throws -> DraftRef? {
        guard let data = try vault.read("draft|" + access.account) else { return nil }
        let ref = try JSONDecoder().decode(DraftRef.self, from: data)
        if let identity = ref.identity, identity != access.sender.id { throw SyncError.locked }
        guard Wire.valid(ref.id), ref.version > 0, ref.operation.map(Wire.valid) ?? true else {
            throw SyncError.invalid
        }
        return ref
    }

    private func remember(_ ref: DraftRef?, _ access: Access) throws {
        try vault.store(try ref.map { try JSONEncoder().encode($0) }, as: "draft|" + access.account)
    }

    func newDraft(_ access: Access) throws {
        guard let ref = try reference(access), ref.terminal == "sent" || ref.terminal == "failed" else {
            throw SyncError.locked
        }
        try remember(nil, access)
    }

    func load(_ ref: DraftRef, _ access: Access) async throws -> RemoteDraft {
        guard access.draft, !ref.submitted, Wire.valid(ref.id) else { throw SyncError.locked }
        let draft: RemoteDraft = try await api("drafts/" + ref.id)
        try draft.check(access)
        guard draft.id == ref.id, draft.version >= ref.version else { throw SyncError.invalid }
        return draft
    }

    func save(_ access: Access, previous: RemoteDraft?, subject: String, text original: String,
              testLetter: Bool = false) async throws -> RemoteDraft {
        if testLetter {
            guard instance.personal, options.upstream, access.send else { throw SyncError.locked }
        }
        let text = testLetter ? original + "\n\nLetterRoost: " + UUID().uuidString : original
        let ref = try reference(access)
        guard access.draft, ref?.submitted != true, ref?.id == previous?.id,
              !subject.contains(where: { $0.isNewline || $0 == "\0" }) else { throw SyncError.locked }
        var fields: [String:Any] = ["subject":subject, "text":text]
        let path: String
        if let previous {
            try previous.check(access)
            path = "drafts/" + previous.id
        } else {
            path = "drafts"
            fields["account_id"] = access.account
            fields["identity_id"] = access.sender.id
            fields["to"] = [instance.owner]
            fields["cc"] = [String]()
            fields["bcc"] = [String]()
        }
        let draft: RemoteDraft = try await api(path, method: previous == nil ? "POST" : "PATCH",
            body: JSONSerialization.data(withJSONObject: fields), version: previous?.version,
            expected: previous == nil ? 201 : 200)
        try draft.check(access)
        guard draft.subject.utf8.elementsEqual(subject.utf8), draft.text.utf8.elementsEqual(text.utf8),
              draft.version == (previous?.version ?? 0) + 1,
              previous == nil || draft.id == previous?.id else { throw SyncError.invalid }
        var saved = DraftRef(id: draft.id, version: draft.version)
        if instance.personal { saved.identity = access.sender.id }
        if testLetter { saved.fingerprint = try saved.digest(access, subject: subject, text: text) }
        try remember(saved, access)
        return draft
    }

    func review(_ draft: RemoteDraft, _ access: Access) throws -> URL {
        try draft.check(access)
        guard access.send, let device = auth?.tokens.device_id else { throw SyncError.locked }
        return try instance.endpoint("client-web/send", ["device_id": device, "draft_id": draft.id])
    }

    func submit(_ draft: RemoteDraft, _ access: Access) async throws {
        let fresh = try await self.access()
        guard fresh.send, fresh.account == access.account, fresh.sender.id == access.sender.id,
              access.send, let current = try reference(access), !current.submitted,
              current.id == draft.id else { throw SyncError.locked }
        let latest = try await load(current, access)
        guard latest == draft,
              latest.subject.utf8.elementsEqual(draft.subject.utf8),
              latest.text.utf8.elementsEqual(draft.text.utf8),
              try reference(access)?.submitted == false else { throw SyncError.locked }
        var ref = DraftRef(id: draft.id, version: draft.version, submitted: true)
        ref.identity = current.identity
        if let expected = current.fingerprint {
            guard current.version == draft.version,
                  try current.digest(access, subject: draft.subject, text: draft.text) == expected else {
                throw SyncError.locked
            }
            ref.fingerprint = expected
        }
        try remember(ref, access)
        let result: Delivery
        do {
            result = try await api("drafts/\(draft.id)/send", method: "POST", body: Data("{}".utf8),
                                   version: draft.version, expected: 202)
        } catch SyncError.http(403) {
            // Definite pre-acceptance refusal (e.g. expired Web approval).
            try remember(current, access)
            throw SyncError.http(403)
        }
        try result.check(ref)
        ref.operation = result.id
        try remember(ref, access)
    }

    func lookup(_ access: Access) async throws -> String {
        guard access.send, var ref = try reference(access), ref.submitted, ref.terminal == nil else { throw SyncError.locked }
        let result: Delivery
        if let id = ref.operation {
            result = try await api("sends/" + id)
        } else {
            result = try await api("sends", query: ["draft_id":ref.id, "version":String(ref.version)])
        }
        try result.check(ref)
        ref.operation = result.id
        if ["sent","failed"].contains(result.state) { ref.terminal = result.state }
        try remember(ref, access)
        return result.state
    }
}
#endif
