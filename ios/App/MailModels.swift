import Foundation

struct MailNavigation: Decodable {
    struct Account: Decodable, Identifiable {
        let id, name, email: String
        let unreadCount: Int
        var label: String { name.isEmpty ? email : name }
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
}

struct MailItem: Decodable, Identifiable {
    struct Attachment: Decodable, Identifiable {
        let id, filename: String
        let size: Int64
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
    let textBody, sanitizedHtml, remoteRemoveMode, remoteRemoveError: String?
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

struct MailReply: Decodable {
    let accountId, subject, textBody: String
    let to: [MailAddress]?
}

struct MailDraftSeed: Identifiable {
    let id = UUID()
    let account: String
    var to = ""
    var subject = ""
    var body = ""
}

enum MailBox: Hashable {
    case inbox, starred, sent, all, legacy
    case folder(String)

    var attributes: (title: String, icon: String, key: String) {
        switch self {
        case .inbox: return ("收件箱", "tray", "inbox")
        case .starred: return ("星标邮件", "star", "starred")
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
