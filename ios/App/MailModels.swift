import Foundation

struct MailNavigation: Decodable {
    struct Account: Decodable, Identifiable {
        let id, name, email: String
        let unreadCount: Int
        let sensitivity: String?
        let syncStatus: String?
        let lastError: String?

        var label: String { name.isEmpty ? email : name }
        var isWork: Bool { sensitivity == "work" }
        var hasSyncError: Bool { syncStatus == "error" || syncStatus == "auth_error" }

        var syncErrorBadge: String {
            let detail = (lastError ?? "").lowercased()
            if detail.contains("unsafe login") { return "策略拒绝" }
            if syncStatus == "auth_error" || detail.contains("oauth") || detail.contains("invalid_grant") || detail.contains("auth") {
                return "认证失效"
            }
            if detail.contains("timeout") || detail.contains("deadline") { return "连接超时" }
            if detail.contains("eof") || detail.contains("closed") { return "连接中断" }
            return "同步异常"
        }

        var syncErrorSummary: String {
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
    struct Folder: Decodable, Identifiable {
        let id, path, kind: String
        let count: Int
    }
    let accounts: [Account]
    let folders: [Folder]
    let unified: [String: Int]
}

struct MailAddress: Decodable {
    let address: String
    let name: String?

    var formatted: String {
        guard let name, !name.isEmpty else { return address }
        let quoted = name.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")
        return "\"\(quoted)\" <\(address)>"
    }
}

struct MailItem: Decodable, Identifiable {
    struct Attachment: Decodable, Identifiable {
        let id, filename: String
        let size: Int64
        let contentType: String?
        let contentId: String?
        let isInline: Bool?
    }
    struct Reference: Decodable, Identifiable {
        let id, path: String
    }
    struct Related: Decodable, Identifiable {
        let id, fromText, snippet: String
    }
    let id, accountId, accountName, fromText, toText, subject, snippet, dateUtc: String
    let from, cc: [MailAddress]?
    let isSent: Bool
    let state: String
    var isRead, isStarred: Bool
    let hasAttachments: Bool?
    let textBody, sanitizedHtml, parseWarning, remoteRemoveMode, remoteRemoveError: String?
    let attachments: [Attachment]?
    let folders: [Reference]?
    let thread: [Related]?

    var canArchive: Bool {
        !isSent && (state == "ARCHIVED_LOCAL" || state == "REMOTE_REMOVE_FAILED")
    }
    var title: String { subject.isEmpty ? "（无主题）" : subject }
    var sender: String {
        if isSent { return "致 " + toText }
        if let name = from?.first?.name, !name.isEmpty { return name }
        return from?.first?.address ?? fromText
    }
    private static let preciseDate: ISO8601DateFormatter = {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return formatter
    }()
    private static let wholeDate = ISO8601DateFormatter()

    var date: Date? {
        Self.preciseDate.date(from: dateUtc) ?? Self.wholeDate.date(from: dateUtc)
    }
    var path: String { "/api/messages/" + mailSegment(id) }
}

struct MailPage: Decodable {
    let items: [MailItem]
    let total: Int
}

struct MailDetailResponse: Decodable { let message: MailItem }

struct MailSuggestedFrom: Decodable {
    let address: String
    let displayName: String?
    let replyTo: String?
}

struct MailReply: Decodable {
    let mode: String?
    let accountId, subject, textBody: String
    let to, cc: [MailAddress]?
    let suggestedFrom: MailSuggestedFrom?
    let inReplyTo: String?
    let references: [String]?
    let replyToMessageId: String?
    let forwardSourceMessageId: String?
}

struct MailDraftSummary: Decodable, Identifiable {
    struct Attachment: Decodable, Identifiable {
        let id, filename: String
        let size: Int64
    }
    let id, accountId, accountName, accountEmail: String
    let accountSensitivity: String?
    let subject, textBody, htmlBody, updatedAt: String
    let createdBy: String?
    let to: [MailAddress]?
    let attachments: [Attachment]?

    var title: String { subject.isEmpty ? "（无主题草稿）" : subject }
    var isWork: Bool { accountSensitivity == "work" }
    var isAICreated: Bool {
        guard let actor = createdBy?.trimmingCharacters(in: .whitespacesAndNewlines), !actor.isEmpty else { return false }
        return actor != "web"
    }
    var recipientSummary: String {
        let list = (to ?? []).map { $0.name?.isEmpty == false ? ($0.name ?? $0.address) : $0.address }
        return list.isEmpty ? "（未填收件人）" : list.joined(separator: ", ")
    }
}

struct MailDraftListResponse: Decodable {
    let drafts: [MailDraftSummary]
}

struct MailDraftSeed: Identifiable {
    let id = UUID()
    let account: String
    var initialDraftId = ""
    var mode = "compose"
    var from = ""
    var fromName = ""
    var replyTo = ""
    var to = ""
    var cc = ""
    var subject = ""
    var body = ""
    var inReplyTo = ""
    var references: [String] = []
    var replyToMessageId = ""
    var forwardSourceMessageId = ""
}

enum MailBox: Hashable {
    case inbox, starred, drafts, sent, all, legacy
    case folder(String)

    var attributes: (title: String, icon: String, key: String) {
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
}

struct MailFilter: Equatable {
    var account = ""
    var box = MailBox.inbox
    var search = ""
    var attachmentsOnly = false

    func path(offset: Int) -> String {
        var parts = ["limit=40", "offset=\(offset)"]
        if case .folder(let path) = box { parts.append("folder=" + mailSegment(path)) }
        else { parts.append("view=" + box.attributes.key) }
        if !account.isEmpty { parts.append("account_id=" + mailSegment(account)) }
        let query = search.trimmingCharacters(in: .whitespacesAndNewlines)
        if !query.isEmpty { parts.append("q=" + mailSegment(query)) }
        if attachmentsOnly { parts.append("has_attachment=true") }
        return "/api/messages?" + parts.joined(separator: "&")
    }
}

func mailSegment(_ value: String) -> String {
    let allowed = CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_~.")
    return value.addingPercentEncoding(withAllowedCharacters: allowed) ?? ""
}

extension WebSession {
    func mailGet<T: Decodable>(_ type: T.Type, _ path: String) async throws -> T {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        let bytes = try await request(path)
        return try decoder.decode(type, from: bytes)
    }

    func mailWrite(_ path: String, _ fields: [String: Any], method: String = "POST") async throws {
        let data = try JSONSerialization.data(withJSONObject: fields)
        _ = try await request(path, method: method, body: data)
    }
}
