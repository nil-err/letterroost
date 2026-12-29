import Foundation

public struct MailNavigation: Codable, Equatable, Sendable {
    public struct Account: Codable, Identifiable, Equatable, Sendable {
        public let id: String
        public let name: String
        public let email: String
        public let providerType: String?
        public let unreadCount: Int
        public let inboxCount: Int?
        public let sentCount: Int?
        public let totalCount: Int?
        public let sensitivity: String?
        public let syncStatus: String?
        public let lastError: String?

        public init(
            id: String,
            name: String,
            email: String,
            providerType: String? = nil,
            unreadCount: Int = 0,
            inboxCount: Int? = nil,
            sentCount: Int? = nil,
            totalCount: Int? = nil,
            sensitivity: String? = nil,
            syncStatus: String? = nil,
            lastError: String? = nil
        ) {
            self.id = id
            self.name = name
            self.email = email
            self.providerType = providerType
            self.unreadCount = unreadCount
            self.inboxCount = inboxCount
            self.sentCount = sentCount
            self.totalCount = totalCount
            self.sensitivity = sensitivity
            self.syncStatus = syncStatus
            self.lastError = lastError
        }

        public var label: String { name.isEmpty ? email : name }
        public var isWork: Bool { sensitivity?.lowercased() == "work" }
        public var hasSyncError: Bool { syncStatus == "error" || syncStatus == "auth_error" }

        public var syncErrorBadge: String {
            let detail = (lastError ?? "").lowercased()
            if detail.contains("unsafe login") { return "策略拒绝" }
            if syncStatus == "auth_error" || detail.contains("oauth") || detail.contains("invalid_grant") || detail.contains("auth") {
                return "认证失效"
            }
            if detail.contains("timeout") || detail.contains("deadline") { return "连接超时" }
            if detail.contains("eof") || detail.contains("closed") { return "连接中断" }
            return "同步异常"
        }

        public var syncErrorSummary: String {
            let detail = (lastError ?? "").lowercased()
            if detail.contains("unsafe login") {
                return "邮箱策略拒绝登录，请在网页版检查客户端授权设置"
            }
            if syncStatus == "auth_error" || detail.contains("oauth") || detail.contains("invalid_grant") || detail.contains("auth") {
                return "认证已失效，请在网页版设置中重新授权或更新密码"
            }
            if detail.contains("timeout") || detail.contains("deadline") {
                return "连接超时，系统将自动退避重试"
            }
            if detail.contains("eof") || detail.contains("closed") {
                return "上游连接意外断开，可点击重试"
            }
            return "同步异常，可点击重试或在网页版查看设置"
        }
    }

    public struct Folder: Codable, Identifiable, Equatable, Hashable, Sendable {
        public let id: String
        public let path: String
        public let name: String?
        public let parentPath: String?
        public let kind: String
        public let count: Int

        public init(id: String, path: String, name: String? = nil, parentPath: String? = nil, kind: String, count: Int) {
            self.id = id
            self.path = path
            self.name = name
            self.parentPath = parentPath
            self.kind = kind
            self.count = count
        }

        public var displayName: String {
            if let name, !name.isEmpty { return name }
            return path.split(separator: "/").last.map(String.init) ?? path
        }

        public var depth: Int {
            max(0, path.split(separator: "/").count - 1)
        }
    }

    public var accounts: [Account]
    public var folders: [Folder]
    public var unified: [String: Int]

    public init(accounts: [Account], folders: [Folder], unified: [String: Int]) {
        self.accounts = accounts
        self.folders = folders
        self.unified = unified
    }

    public var workAccountIDs: Set<String> {
        Set(accounts.filter { $0.sensitivity?.lowercased() != "personal" }.map(\.id))
    }
}

public struct MailAddress: Codable, Equatable, Hashable, Sendable {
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

public struct MailItem: Codable, Identifiable, Equatable, Sendable {
    public struct Attachment: Codable, Identifiable, Equatable, Sendable {
        public let id: String
        public let partId: String?
        public let filename: String
        public let size: Int64
        public let contentType: String?
        public let contentId: String?
        public let isInline: Bool?

        public init(
            id: String,
            partId: String? = nil,
            filename: String,
            size: Int64,
            contentType: String? = nil,
            contentId: String? = nil,
            isInline: Bool? = nil
        ) {
            self.id = id
            self.partId = partId
            self.filename = filename
            self.size = size
            self.contentType = contentType
            self.contentId = contentId
            self.isInline = isInline
        }
    }

    public struct FolderRef: Codable, Identifiable, Equatable, Hashable, Sendable {
        public let id: String
        public let path: String
        public let kind: String?

        public init(id: String, path: String, kind: String? = nil) {
            self.id = id
            self.path = path
            self.kind = kind
        }
    }

    public struct ThreadEntry: Codable, Identifiable, Equatable, Sendable {
        public let id: String
        public let fromText: String
        public let subject: String?
        public let snippet: String
        public let dateUtc: String?
        public let isSent: Bool?
        public let isRead: Bool?
        public let isCurrent: Bool?

        public init(
            id: String,
            fromText: String,
            subject: String? = nil,
            snippet: String,
            dateUtc: String? = nil,
            isSent: Bool? = nil,
            isRead: Bool? = nil,
            isCurrent: Bool? = nil
        ) {
            self.id = id
            self.fromText = fromText
            self.subject = subject
            self.snippet = snippet
            self.dateUtc = dateUtc
            self.isSent = isSent
            self.isRead = isRead
            self.isCurrent = isCurrent
        }

        public var date: Date? { RFC3339Date.parse(dateUtc) }
    }

    public let id: String
    public let accountId: String
    public let accountName: String
    public let accountEmail: String?
    public let accountProvider: String?
    public let accountSensitivity: String?
    public let threadId: String?
    public let fromText: String
    public let from: [MailAddress]?
    public let toText: String
    public let to: [MailAddress]?
    public let cc: [MailAddress]?
    public let subject: String
    public var snippet: String
    public let dateUtc: String
    public let isSent: Bool
    public var isRead: Bool
    public var isStarred: Bool
    public var state: String
    public var inboxActive: Bool?
    public let hasAttachments: Bool?
    public let attachmentCount: Int?
    public var textBody: String?
    public var sanitizedHtml: String?
    public var parseWarning: String?
    public let remoteRemoveMode: String?
    public let remoteRemoveError: String?
    public var attachments: [Attachment]?
    public var folders: [FolderRef]?
    public var thread: [ThreadEntry]?

    public init(
        id: String,
        accountId: String,
        accountName: String = "",
        accountEmail: String? = nil,
        accountProvider: String? = nil,
        accountSensitivity: String? = nil,
        threadId: String? = nil,
        fromText: String = "",
        from: [MailAddress]? = nil,
        toText: String = "",
        to: [MailAddress]? = nil,
        cc: [MailAddress]? = nil,
        subject: String = "",
        snippet: String = "",
        dateUtc: String = "",
        isSent: Bool = false,
        isRead: Bool = false,
        isStarred: Bool = false,
        state: String = "ARCHIVED_LOCAL",
        inboxActive: Bool? = nil,
        hasAttachments: Bool? = nil,
        attachmentCount: Int? = nil,
        textBody: String? = nil,
        sanitizedHtml: String? = nil,
        parseWarning: String? = nil,
        remoteRemoveMode: String? = nil,
        remoteRemoveError: String? = nil,
        attachments: [Attachment]? = nil,
        folders: [FolderRef]? = nil,
        thread: [ThreadEntry]? = nil
    ) {
        self.id = id
        self.accountId = accountId
        self.accountName = accountName
        self.accountEmail = accountEmail
        self.accountProvider = accountProvider
        self.accountSensitivity = accountSensitivity
        self.threadId = threadId
        self.fromText = fromText
        self.from = from
        self.toText = toText
        self.to = to
        self.cc = cc
        self.subject = subject
        self.snippet = snippet
        self.dateUtc = dateUtc
        self.isSent = isSent
        self.isRead = isRead
        self.isStarred = isStarred
        self.state = state
        self.inboxActive = inboxActive
        self.hasAttachments = hasAttachments
        self.attachmentCount = attachmentCount
        self.textBody = textBody
        self.sanitizedHtml = sanitizedHtml
        self.parseWarning = parseWarning
        self.remoteRemoveMode = remoteRemoveMode
        self.remoteRemoveError = remoteRemoveError
        self.attachments = attachments
        self.folders = folders
        self.thread = thread
    }

    public var isWork: Bool { accountSensitivity?.lowercased() == "work" }
    public var canArchive: Bool {
        !isSent && (state == "ARCHIVED_LOCAL" || state == "REMOTE_REMOVE_FAILED")
    }
    public var isInCollect: Bool {
        folders?.contains(where: { $0.path == "Collect" }) == true
    }
    public var title: String { subject.isEmpty ? "（无主题）" : subject }
    public var sender: String {
        if isSent { return "致 " + toText }
        if let name = from?.first?.name, !name.isEmpty { return name }
        return from?.first?.address ?? fromText
    }
    public var avatarSeedKey: String {
        if isSent {
            return to?.first?.address ?? toText
        }
        return from?.first?.address ?? sender
    }
    public var effectiveHasAttachments: Bool {
        if let hasAttachments { return hasAttachments }
        if let attachmentCount, attachmentCount > 0 { return true }
        return !(attachments ?? []).isEmpty
    }
    public var date: Date? { RFC3339Date.parse(dateUtc) }
    public var path: String { "/api/messages/" + mailSegment(id) }

    /// Strips bodies, attachments, thread data for ALL items, and strips `snippet` for work/non-personal accounts
    /// so work email summaries and message bodies are NEVER written to disk cache.
    public func redactedForCache(workAccountIDs: Set<String> = []) -> MailItem {
        var copy = self
        copy.textBody = nil
        copy.sanitizedHtml = nil
        copy.parseWarning = nil
        copy.attachments = nil
        copy.thread = nil
        let isPersonal = accountSensitivity?.lowercased() == "personal" && !workAccountIDs.contains(accountId)
        if !isPersonal {
            copy.snippet = ""
        }
        return copy
    }
}

public struct MailPage: Decodable, Sendable {
    public let items: [MailItem]
    public let total: Int
    public let limit: Int?
    public let offset: Int?
}

public struct MailDetailResponse: Decodable, Sendable {
    public let message: MailItem
}

public struct BatchFailureDTO: Decodable, Equatable, Sendable {
    public let id: String
    public let error: String
}

public struct BatchFlagsResponse: Decodable, Equatable, Sendable {
    public let updated: [String]
    public let failed: [BatchFailureDTO]
}

public struct BatchArchiveResponse: Decodable, Equatable, Sendable {
    public let archived: [String]
    public let failed: [BatchFailureDTO]
}

public struct MailSuggestedFrom: Decodable, Sendable {
    public let address: String
    public let displayName: String?
    public let replyTo: String?
}

public struct MailReply: Decodable, Sendable {
    public let mode: String?
    public let accountId: String
    public let subject: String
    public let textBody: String
    public let to: [MailAddress]?
    public let cc: [MailAddress]?
    public let suggestedFrom: MailSuggestedFrom?
    public let inReplyTo: String?
    public let references: [String]?
    public let replyToMessageId: String?
    public let forwardSourceMessageId: String?
}

public struct MailDraftSummary: Decodable, Identifiable, Equatable, Sendable {
    public struct Attachment: Decodable, Identifiable, Equatable, Sendable {
        public let id: String
        public let filename: String
        public let size: Int64
    }

    public let id: String
    public let accountId: String
    public let accountName: String
    public let accountEmail: String
    public let accountSensitivity: String?
    public let subject: String
    public let textBody: String
    public let htmlBody: String
    public let updatedAt: String
    public let createdBy: String?
    public let to: [MailAddress]?
    public let cc: [MailAddress]?
    public let bcc: [MailAddress]?
    public let attachments: [Attachment]?

    public var title: String { subject.isEmpty ? "（无主题草稿）" : subject }
    public var isWork: Bool { accountSensitivity?.lowercased() == "work" }
    public var hasRichHTML: Bool { !htmlBody.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
    public var isAICreated: Bool {
        guard let actor = createdBy?.trimmingCharacters(in: .whitespacesAndNewlines), !actor.isEmpty else {
            return false
        }
        return actor != "web"
    }
    public var recipientSummary: String {
        let list = (to ?? []).map { ($0.name?.isEmpty == false) ? ($0.name ?? $0.address) : $0.address }
        return list.isEmpty ? "（未填收件人）" : list.joined(separator: ", ")
    }
    public var updatedDate: Date? { RFC3339Date.parse(updatedAt) }
}

public struct MailDraftListResponse: Decodable, Sendable {
    public let drafts: [MailDraftSummary]
}

public struct MailDraftSeed: Identifiable, Equatable, Sendable {
    public let id: UUID
    public let account: String
    public var initialDraftId: String
    public var mode: String
    public var from: String
    public var fromName: String
    public var replyTo: String
    public var to: String
    public var cc: String
    public var bcc: String
    public var subject: String
    public var body: String
    public var inReplyTo: String
    public var references: [String]
    public var replyToMessageId: String
    public var forwardSourceMessageId: String
    public var forceConvertHTMLToPlainText: Bool
    public var expectedDraftDigest: String

    public init(
        id: UUID = UUID(),
        account: String,
        initialDraftId: String = "",
        mode: String = "compose",
        from: String = "",
        fromName: String = "",
        replyTo: String = "",
        to: String = "",
        cc: String = "",
        bcc: String = "",
        subject: String = "",
        body: String = "",
        inReplyTo: String = "",
        references: [String] = [],
        replyToMessageId: String = "",
        forwardSourceMessageId: String = "",
        forceConvertHTMLToPlainText: Bool = false,
        expectedDraftDigest: String = ""
    ) {
        self.id = id
        self.account = account
        self.initialDraftId = initialDraftId
        self.mode = mode
        self.from = from
        self.fromName = fromName
        self.replyTo = replyTo
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.body = body
        self.inReplyTo = inReplyTo
        self.references = references
        self.replyToMessageId = replyToMessageId
        self.forwardSourceMessageId = forwardSourceMessageId
        self.forceConvertHTMLToPlainText = forceConvertHTMLToPlainText
        self.expectedDraftDigest = expectedDraftDigest
    }
}

public enum MailBox: Hashable, Codable, Sendable {
    case inbox
    case starred
    case drafts
    case sent
    case all
    case legacy
    case folder(String)

    public var attributes: (title: String, icon: String, key: String) {
        switch self {
        case .inbox: return ("收件箱", "tray", "inbox")
        case .starred: return ("星标", "star", "starred")
        case .drafts: return ("草稿箱", "doc.text", "drafts")
        case .sent: return ("已发送", "paperplane", "sent")
        case .all: return ("全部邮件", "tray.full", "all")
        case .legacy: return ("历史归档", "archivebox", "legacy_temp")
        case .folder(let path): return (path, "folder", "folder")
        }
    }

    public var cacheIdentifier: String {
        switch self {
        case .folder(let path): return "folder:\(path)"
        default: return attributes.key
        }
    }
}

public struct MailFilter: Equatable, Hashable, Codable, Sendable {
    public var account: String
    public var box: MailBox
    public var search: String
    public var unreadOnly: Bool
    public var attachmentsOnly: Bool

    public init(
        account: String = "",
        box: MailBox = .inbox,
        search: String = "",
        unreadOnly: Bool = false,
        attachmentsOnly: Bool = false
    ) {
        self.account = account
        self.box = box
        self.search = search
        self.unreadOnly = unreadOnly
        self.attachmentsOnly = attachmentsOnly
    }

    public var isCacheable: Bool {
        box != .drafts && search.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    public var cacheBucketKey: String {
        let raw = "acct=\(account)|box=\(box.cacheIdentifier)|u=\(unreadOnly ? 1 : 0)|a=\(attachmentsOnly ? 1 : 0)"
        return SiteURL.shortSHA256(raw)
    }

    public func path(offset: Int, limit: Int = 40) -> String {
        var parts = ["limit=\(limit)", "offset=\(offset)"]
        if case .folder(let path) = box {
            parts.append("folder=" + mailSegment(path))
        } else {
            parts.append("view=" + box.attributes.key)
        }
        if !account.isEmpty {
            parts.append("account_id=" + mailSegment(account))
        }
        let query = search.trimmingCharacters(in: .whitespacesAndNewlines)
        if !query.isEmpty {
            parts.append("q=" + mailSegment(query))
        }
        if unreadOnly && box != .sent && box != .drafts {
            parts.append("unread_only=1")
        }
        if attachmentsOnly && box != .drafts {
            parts.append("has_attachment=true")
        }
        return "/api/messages?" + parts.joined(separator: "&")
    }
}
