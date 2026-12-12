import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

// The demo cannot be pointed at an external host. Each synthetic grant has one account.
final class Client {
    typealias Tokens = Wire.Tokens
    let port: UInt16
    let account: String
    let grant: String
    let isPilot: Bool
    private var tokens: Tokens?
    @MainActor var permitsModify: Bool {
        !isPilot || tokens?.scopes.contains("mail.modify") == true
    }
    private let session: URLSession
    private let prefix = "hub/"

    convenience init(port: UInt16, account: String, grant: String) throws {
        try self.init(port: port, account: account, grant: grant, tokens: nil)
    }

    convenience init(port: UInt16, account: String, pilot: Tokens) throws {
        guard pilot.valid else { throw SyncError.invalid }
        try self.init(port: port, account: account, grant: pilot.device_id, tokens: pilot)
    }

    private init(port: UInt16, account: String, grant: String, tokens: Tokens?) throws {
        guard port > 0, Self.valid(account), Self.valid(grant) else { throw SyncError.invalid }
        self.tokens = tokens
        self.isPilot = tokens != nil
        self.port = port
        self.account = account
        self.grant = grant
        let config = URLSessionConfiguration.ephemeral
        config.httpCookieStorage = nil
        config.urlCredentialStorage = nil
        config.urlCache = nil
        config.connectionProxyDictionary = [:]
        config.timeoutIntervalForRequest = 8
        session = URLSession(configuration: config, delegate: NoRedirect(), delegateQueue: nil)
    }

    static func valid(_ value: String) -> Bool { Wire.valid(value) }

    @MainActor func discover() async throws -> Discovery {
        let result: Discovery = try await request(".well-known/mailhub", anonymous: true)
        guard result.versions.contains("v1"), result.api.hasSuffix("/"),
              result.api.dropLast().split(separator: "/", omittingEmptySubsequences: false)
                .allSatisfy({ Self.valid(String($0)) }), result.api.count > 1 else { throw SyncError.invalid }
        return result
    }

    @MainActor func request<T: Decodable>(_ path: String, query: [String: String] = [:],
                               anonymous: Bool = false, mutation: Mutation? = nil) async throws -> T {
        var url = URLComponents()
        url.scheme = "http"
        url.host = "127.0.0.1"
        url.port = Int(port)
        url.path = "/" + prefix + path
        if !query.isEmpty { url.queryItems = query.map { URLQueryItem(name: $0.key, value: $0.value) } }
        guard let endpoint = url.url else { throw SyncError.invalid }
        var request = URLRequest(url: endpoint)
        if !anonymous {
            guard !isPilot || tokens != nil else { throw SyncError.locked }
            let bearer = tokens?.access_token ?? "fixture-\(grant)-\(account)"
            request.setValue("Bearer " + bearer, forHTTPHeaderField: "Authorization")
        }
        if let change = mutation {
            request.httpMethod = "PATCH"
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            request.setValue(change.key, forHTTPHeaderField: "Idempotency-Key")
            request.setValue("\"\(change.version)\"", forHTTPHeaderField: "If-Match")
            request.httpBody = try JSONEncoder().encode([change.flag.rawValue: change.target])
        }
        return try await perform(request)
    }

    // Consume before awaiting. A timeout may already have rotated the pair,
    // and sending the same refresh token twice revokes the entire family.
    @MainActor func renewPilot() async throws {
        guard let old = tokens else { throw SyncError.locked }
        tokens = nil
        let next: Tokens = try await form("token", "grant_type=refresh_token&refresh_token=\(old.refresh_token)")
        guard next.valid, next.device_id == grant, next.scopes.isSubset(of: old.scopes),
              next.refresh_token != old.refresh_token,
              next.access_token != old.access_token else { throw SyncError.invalid }
        tokens = next
    }

    @MainActor func revokePilot() async throws {
        struct Empty: Decodable {}
        guard let old = tokens else { throw SyncError.locked }
        tokens = nil
        let _: Empty = try await form("revoke", "token=\(old.refresh_token)")
    }

    private func form<T: Decodable>(_ action: String, _ body: String) async throws -> T {
        guard let url = URL(string: "http://127.0.0.1:\(port)/\(prefix)oauth/\(action)") else {
            throw SyncError.invalid
        }
        var request = URLRequest(url: url)
        request.httpMethod = "POST"
        request.setValue("application/x-www-form-urlencoded", forHTTPHeaderField: "Content-Type")
        request.httpBody = Data("client_id=test&\(body)".utf8)
        return try await perform(request)
    }

    private func perform<T: Decodable>(_ request: URLRequest) async throws -> T {
        let (data, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse else { throw SyncError.invalid }
        guard http.statusCode == 200 else { throw SyncError.http(http.statusCode) }
        return try JSONDecoder().decode(T.self, from: data)
    }
}
