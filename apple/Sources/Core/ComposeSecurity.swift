import Foundation
import UniformTypeIdentifiers

public struct ComposeAccount: Decodable, Identifiable, Equatable, Sendable {
    public struct Identity: Decodable, Identifiable, Equatable, Sendable {
        public let id: String
        public let email: String
        public let display_name: String
        public let reply_to: String
        public let is_default: Bool

        public init(id: String, email: String, display_name: String, reply_to: String, is_default: Bool) {
            self.id = id
            self.email = email
            self.display_name = display_name
            self.reply_to = reply_to
            self.is_default = is_default
        }
    }

    public let id: String
    public let name: String
    public let email: String
    public let sync_status: String
    public let sensitivity: String?
    public let allow_custom_from: Bool?
    public let allowed_from_domains: [String]?
    public let identities: [Identity]?
    public let has_credentials: Bool

    public init(
        id: String,
        name: String,
        email: String,
        sync_status: String = "idle",
        sensitivity: String? = nil,
        allow_custom_from: Bool? = nil,
        allowed_from_domains: [String]? = nil,
        identities: [Identity]? = nil,
        has_credentials: Bool = true
    ) {
        self.id = id
        self.name = name
        self.email = email
        self.sync_status = sync_status
        self.sensitivity = sensitivity
        self.allow_custom_from = allow_custom_from
        self.allowed_from_domains = allowed_from_domains
        self.identities = identities
        self.has_credentials = has_credentials
    }

    public var isWork: Bool { sensitivity?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() == "work" }
    public var allowsCustomFrom: Bool { allow_custom_from == true }
    public var allowedDomains: [String] { allowed_from_domains ?? [] }
    public var menuSectionTitle: String { (name.isEmpty ? email : name) + (isWork ? "（工作邮箱）" : "") }

    public var senders: [Identity] {
        var result = identities ?? []
        if !email.isEmpty && !result.contains(where: { $0.email.lowercased() == email.lowercased() }) {
            result.insert(
                Identity(id: "primary", email: email, display_name: "", reply_to: "", is_default: false),
                at: 0
            )
        }
        return result
    }

    public func allowsSenderAddress(_ address: String) -> Bool {
        let clean = address.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !clean.isEmpty else { return false }
        if senders.contains(where: { $0.email.lowercased() == clean }) { return true }
        guard allowsCustomFrom else { return false }
        let parts = clean.split(separator: "@", omittingEmptySubsequences: false)
        guard parts.count == 2, !parts[0].isEmpty, !parts[1].isEmpty else { return false }
        let domain = String(parts[1])
        let allowed = allowedDomains
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }
            .filter { !$0.isEmpty }
        guard !allowed.isEmpty else { return false }
        return allowed.contains(domain)
    }
}

public struct ComposeFile: Decodable, Identifiable, Equatable, Sendable {
    public let id: String
    public let filename: String
    public let size: Int64

    public init(id: String, filename: String, size: Int64) {
        self.id = id
        self.filename = filename
        self.size = size
    }
}

public struct ComposeDraft: Decodable, Identifiable, Equatable, Sendable {
    public struct Address: Decodable, Equatable, Sendable {
        public let address: String
        public let name: String?

        public init(address: String, name: String? = nil) {
            self.address = address
            self.name = name
        }

        public var formatted: String {
            guard let name, !name.isEmpty else { return address }
            let quoted = name
                .replacingOccurrences(of: "\\", with: "\\\\")
                .replacingOccurrences(of: "\"", with: "\\\"")
            return "\"\(quoted)\" <\(address)>"
        }
    }

    public let id: String
    public let account_id: String
    public let account_email: String
    public let from_address: String
    public let from_name: String
    public let reply_to: String
    public let account_sensitivity: String?
    public let subject: String
    public let text_body: String
    public let html_body: String
    public let mode: String
    public let in_reply_to: String
    public let reply_to_message_id: String
    public let forward_source_message_id: String
    public let references: [String]
    public let to: [Address]
    public let cc: [Address]
    public let bcc: [Address]
    public var attachments: [ComposeFile]
    public var content_digest: String

    public init(
        id: String,
        account_id: String,
        account_email: String = "",
        from_address: String = "",
        from_name: String = "",
        reply_to: String = "",
        account_sensitivity: String? = nil,
        subject: String = "",
        text_body: String = "",
        html_body: String = "",
        mode: String = "compose",
        in_reply_to: String = "",
        reply_to_message_id: String = "",
        forward_source_message_id: String = "",
        references: [String] = [],
        to: [Address] = [],
        cc: [Address] = [],
        bcc: [Address] = [],
        attachments: [ComposeFile] = [],
        content_digest: String = ""
    ) {
        self.id = id
        self.account_id = account_id
        self.account_email = account_email
        self.from_address = from_address
        self.from_name = from_name
        self.reply_to = reply_to
        self.account_sensitivity = account_sensitivity
        self.subject = subject
        self.text_body = text_body
        self.html_body = html_body
        self.mode = mode
        self.in_reply_to = in_reply_to
        self.reply_to_message_id = reply_to_message_id
        self.forward_source_message_id = forward_source_message_id
        self.references = references
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.attachments = attachments
        self.content_digest = content_digest
    }
}

public struct ComposeFields: Equatable, Sendable {
    public var account = ""
    public var from = ""
    public var name = ""
    public var replyTo = ""
    public var to = ""
    public var cc = ""
    public var bcc = ""
    public var subject = ""
    public var text = ""
    public var mode = "compose"
    public var inReplyTo = ""
    public var references = [String]()
    public var replyToMessageId = ""
    public var forwardSourceMessageId = ""
    public var forceClearHTML = false

    public init(
        account: String = "",
        from: String = "",
        name: String = "",
        replyTo: String = "",
        to: String = "",
        cc: String = "",
        bcc: String = "",
        subject: String = "",
        text: String = "",
        mode: String = "compose",
        inReplyTo: String = "",
        references: [String] = [],
        replyToMessageId: String = "",
        forwardSourceMessageId: String = "",
        forceClearHTML: Bool = false
    ) {
        self.account = account
        self.from = from
        self.name = name
        self.replyTo = replyTo
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.text = text
        self.mode = mode
        self.inReplyTo = inReplyTo
        self.references = references
        self.replyToMessageId = replyToMessageId
        self.forwardSourceMessageId = forwardSourceMessageId
        self.forceClearHTML = forceClearHTML
    }

    public var hasContent: Bool {
        [to, cc, bcc, subject, text].contains { !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
    }

    public var recipients: [String] {
        RecipientParser.split(to) + RecipientParser.split(cc) + RecipientParser.split(bcc)
    }

    public func payload(original: ComposeDraft?) throws -> Data {
        func addresses(_ line: String, _ previous: [ComposeDraft.Address]?) -> Any {
            if let previous, line == previous.map(\.formatted).joined(separator: ", ") {
                return previous.map { ["name": $0.name ?? "", "address": $0.address] }
            }
            return RecipientParser.split(line)
        }
        let effectiveMode = original?.mode ?? (mode.isEmpty ? "compose" : mode)
        let effectiveInReplyTo = original?.in_reply_to ?? inReplyTo
        let effectiveReferences = original?.references ?? references
        let effectiveReplyToMessageID = original?.reply_to_message_id ?? replyToMessageId
        let effectiveForwardSourceID = original?.forward_source_message_id ?? forwardSourceMessageId
        var fields: [String: Any] = [
            "account_id": account,
            "from_address": from,
            "from_name": name,
            "reply_to": replyTo,
            "to": addresses(to, original?.to),
            "cc": addresses(cc, original?.cc),
            "bcc": addresses(bcc, original?.bcc),
            "subject": subject,
            "text_body": text,
            "mode": effectiveMode,
            "in_reply_to": effectiveInReplyTo,
            "references": effectiveReferences,
            "reply_to_message_id": effectiveReplyToMessageID,
            "forward_source_message_id": effectiveForwardSourceID
        ]
        if forceClearHTML {
            fields["html_body"] = ""
        }
        return try JSONSerialization.data(withJSONObject: fields)
    }
}

public struct ComposeProblem: LocalizedError, Sendable {
    public let errorDescription: String?
    public init(_ text: String) { errorDescription = text }
}

public enum ComposeSecurity: Sendable {
    public static let maxAttachmentBytes = 25 * 1024 * 1024

    public static func rawSensitivity(_ raw: String?) -> String? {
        guard let value = raw?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
              !value.isEmpty else { return nil }
        return value
    }

    /// Fail-closed live sensitivity resolution.
    /// - Returns `"work"` if EITHER account or draft reports `"work"`.
    /// - Returns `"personal"` ONLY when account exists, reports `"personal"`, and draft does not disagree.
    /// - Returns `nil` when uncertain (caller MUST block sending).
    public static func resolveLiveSensitivity(
        accountID: String,
        accounts: [ComposeAccount],
        draft: ComposeDraft?
    ) -> String? {
        let matchedAccount = accounts.first { $0.id == accountID }
        let accSens = rawSensitivity(matchedAccount?.sensitivity)
        let draftSens: String? = (draft?.account_id == accountID)
            ? rawSensitivity(draft?.account_sensitivity)
            : nil
        if accSens == "work" || draftSens == "work" { return "work" }
        guard matchedAccount != nil, accSens == "personal" else { return nil }
        if let draftSens, draftSens != "personal" { return nil }
        return "personal"
    }

    /// Preserves the exact legacy idempotency key prefix (`ios-draft-<id>`) for cross-version deduplication.
    public static func idempotencyKey(forDraftID id: String) -> String {
        "ios-draft-" + id
    }

    /// P1-8 guard: prevents pairing stale plain-text extracted during rich-draft preview with a
    /// newer `content_digest` after remote changes occurred between preview and opening the composer.
    public static func validateRichDraftConversion(expectedDigest: String, fetchedDraft: ComposeDraft) throws {
        let trimmedExpected = expectedDigest.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedExpected.isEmpty else {
            throw ComposeProblem("尚未加载完整草稿校验摘要，请返回草稿箱重新预览后再转为纯文本编辑。")
        }
        guard fetchedDraft.content_digest == trimmedExpected else {
            throw ComposeProblem("草稿内容在预览后已发生变化，请返回草稿箱重新预览确认后再转为纯文本编辑。")
        }
    }

    public static func encodeMultipartFile(url: URL, boundary: String) throws -> Data {
        let scoped = url.startAccessingSecurityScopedResource()
        defer { if scoped { url.stopAccessingSecurityScopedResource() } }
        let handle = try FileHandle(forReadingFrom: url)
        defer { try? handle.close() }
        let name = url.lastPathComponent
            .components(separatedBy: CharacterSet.controlCharacters.union(CharacterSet(charactersIn: "\"\\")))
            .joined(separator: "_")
        let mime = UTType(filenameExtension: url.pathExtension)?.preferredMIMEType ?? "application/octet-stream"
        var data = Data("--\(boundary)\r\nContent-Disposition: form-data; name=\"file\"; filename=\"\(name)\"\r\nContent-Type: \(mime)\r\n\r\n".utf8)
        var count = 0
        while let chunk = try handle.read(upToCount: 64 * 1024), !chunk.isEmpty {
            count += chunk.count
            guard count <= maxAttachmentBytes else {
                throw ComposeProblem("附件超过 25 MB，请选择较小的文件。")
            }
            data.append(chunk)
        }
        data.append(Data("\r\n--\(boundary)--\r\n".utf8))
        return data
    }
}
