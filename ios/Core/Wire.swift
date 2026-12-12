import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

enum SyncError: Error, Equatable {
    case invalid, locked, busy, disk, http(Int)
}

struct Discovery: Decodable {
    let versions: [String]
    let capabilities: [String]
    let api: String
}

struct Items<T: Decodable>: Decodable { let items: [T] }
struct Grant: Decodable {
    let id: String
    let scopes: [String]
}

struct Folder: Codable {
    let id, account_id, name, kind: String
    let version: Int
}

struct Letter: Codable {
    struct Attachment: Codable { let name: String }
    let id, account_id, from, subject, received_at, archive_state, remote_state: String
    let folder_ids: [String]
    let version: Int
    var read, starred: Bool
    var text: String?
    var to, cc: [String]?
    var attachments: [Attachment]?

    func date() throws -> Date {
        let parser = ISO8601DateFormatter()
        if let date = parser.date(from: received_at) { return date }
        parser.formatOptions.insert(.withFractionalSeconds)
        guard let date = parser.date(from: received_at) else { throw SyncError.invalid }
        return date
    }
}

struct Snapshot: Decodable {
    let items: [Letter]
    let next_page, sync_cursor: String?
}

struct Changes: Decodable {
    struct Event: Decodable {
        let event_id, type, id: String
        let version: Int
    }
    let events: [Event]
    let next_cursor: String
    let has_more: Bool
}

enum Flag: String, Codable { case read, starred }

struct Mutation: Codable {
    let id: String
    let flag: Flag
    let target: Bool
    var version: Int
    var key = UUID().uuidString

    func matches(_ mail: Letter) -> Bool {
        (flag == .read ? mail.read : mail.starred) == target
    }
}

final class NoRedirect: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

enum Wire {
    struct Tokens: Codable {
        let device_id, access_token, refresh_token, token_type: String
        let expires_in: Int
        let scope: String

        var scopes: Set<String> { Set(scope.split(separator: " ").map(String.init)) }

        var valid: Bool {
            Wire.valid(device_id) && scopes.contains("mail.read") && token_type == "Bearer" && expires_in == 900 &&
            access_token != refresh_token && [access_token, refresh_token].allSatisfy {
                $0.count == 43 && Wire.valid($0)
            }
        }
    }

    static func valid(_ value: String) -> Bool {
        value.range(of: #"\A[A-Za-z0-9_-]{1,256}\z"#, options: .regularExpression) != nil
    }

}
