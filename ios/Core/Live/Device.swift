#if canImport(CryptoKit) && canImport(Security)
import Foundation
import Security

protocol Vault {
    func read(_ name: String) throws -> Data?
    func store(_ data: Data?, as name: String) throws
}

struct Keychain: Vault {
    let instance: Instance?
    private func query(_ name: String) -> [String:Any] {
        [kSecClass as String: kSecClassGenericPassword,
         kSecAttrService as String: instance.map { Login.client + "|" + $0.base } ?? Login.client + ".settings",
         kSecAttrAccount as String: instance.map { $0.owner + "|" + name } ?? name,
         kSecAttrSynchronizable as String: false]
    }

    func read(_ name: String) throws -> Data? {
        var q = query(name)
        q[kSecReturnData as String] = true
        var value: CFTypeRef?
        let status = SecItemCopyMatching(q as CFDictionary, &value)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = value as? Data else { throw SyncError.disk }
        return data
    }

    func store(_ data: Data?, as name: String) throws {
        var q = query(name)
        guard let data else {
            let status = SecItemDelete(q as CFDictionary)
            guard status == errSecSuccess || status == errSecItemNotFound else { throw SyncError.disk }
            return
        }
        let attrs: [String:Any] = [kSecValueData as String: data,
                                    kSecAttrAccessible as String: kSecAttrAccessibleWhenUnlockedThisDeviceOnly]
        let status = SecItemUpdate(q as CFDictionary, attrs as CFDictionary)
        if status == errSecItemNotFound {
            q.merge(attrs) { _, new in new }
            guard SecItemAdd(q as CFDictionary, nil) == errSecSuccess else { throw SyncError.disk }
        } else if status != errSecSuccess { throw SyncError.disk }
    }
}

struct Authorization: Codable {
    let tokens: Wire.Tokens
    let expires: Date
}

@MainActor
final class Device {
    typealias Transport = (URLRequest) async throws -> (Data, Int)
    private(set) var instance: Instance

    func pin(_ site: Instance) throws {
        guard instance.personal, site.personal, site.base == instance.base, site.owner == instance.owner,
              instance.account == nil, site.account != nil else { throw SyncError.locked }
        instance = site
    }
    let vault: Vault
    private let transport: Transport
    private(set) var auth: Authorization?
    private(set) var capabilities = Set<String>()
    var options: LiveOptions { LiveOptions(capabilities: capabilities) }
    private var rotating = false
    var onLock: () -> Void = {}

    init(_ instance: Instance, vault: Vault, transport: Transport? = nil) {
        self.instance = instance
        self.vault = vault
        if let transport {
            self.transport = transport
        } else {
            let config = URLSessionConfiguration.ephemeral
            config.httpCookieStorage = nil
            config.httpShouldSetCookies = false
            config.urlCredentialStorage = nil
            config.urlCache = nil
            config.timeoutIntervalForResource = 30
            let session = URLSession(configuration: config, delegate: NoRedirect(), delegateQueue: nil)
            self.transport = { request in
                let (data, response) = try await session.data(for: request)
                guard let http = response as? HTTPURLResponse, http.url == request.url else { throw SyncError.invalid }
                return (data, http.statusCode)
            }
        }
    }

    func discover() async throws {
        capabilities = []
        let request = URLRequest(url: try instance.endpoint(".well-known/mailhub"))
        let (data, status) = try await transport(request)
        guard status == 200 else { throw SyncError.http(status) }
        let info = try JSONDecoder().decode(ServiceInfo.self, from: data)
        guard info.supported else { throw SyncError.invalid }
        capabilities = Set(info.capabilities)
    }

    private func form(_ path: String, _ fields: [String:String]) async throws -> Data {
        var request = URLRequest(url: try instance.endpoint("oauth/" + path))
        request.httpMethod = "POST"
        request.setValue("application/x-www-form-urlencoded", forHTTPHeaderField: "Content-Type")
        var form = URLComponents()
        form.queryItems = [URLQueryItem(name: "client_id", value: Login.client)] +
            fields.map { URLQueryItem(name: $0.key, value: $0.value) }
        request.httpBody = form.percentEncodedQuery?.data(using: .utf8)
        let (data, status) = try await transport(request)
        guard status == 200 else { throw SyncError.http(status) }
        return data
    }

    // A replacement grant is deliberately not decodable as Authorization.
    private struct RevokeOnly: Codable { let refresh: String }
    private var unsavedRevoke: String?
    var revokeNotPersisted: Bool { unsavedRevoke != nil }

    private func replacementGrant() throws -> RevokeOnly? {
        guard let data = try vault.read("grant") else { return nil }
        return try? JSONDecoder().decode(RevokeOnly.self, from: data)
    }

    func hasPendingRevoke() throws -> Bool {
        if revokeNotPersisted { return true }
        return try vault.read("revoking") != nil || replacementGrant() != nil
    }

    func restore() throws {
        guard try !hasPendingRevoke() else { return }
        guard let data = try vault.read("grant") else { return }
        let saved = try JSONDecoder().decode(Authorization.self, from: data)
        guard saved.tokens.valid else { throw SyncError.invalid }
        auth = saved
    }

    func issue(_ fields: [String:String], allowed: Set<String>, replacing old: Wire.Tokens? = nil) async throws {
        let started = Date()
        let data = try await form("token", fields)
        let pair = try JSONDecoder().decode(Wire.Tokens.self, from: data)
        guard pair.valid, pair.scopes.isSubset(of: allowed) else { throw SyncError.invalid }
        if let old {
            guard old.device_id == pair.device_id, old.scopes == pair.scopes, old.access_token != pair.access_token,
                  old.refresh_token != pair.refresh_token else { throw SyncError.invalid }
        }
        let next = Authorization(tokens: pair, expires: started.addingTimeInterval(TimeInterval(pair.expires_in)))
        try vault.store(JSONEncoder().encode(next), as: "grant")
        if old != nil { try vault.store(nil, as: "revoking") }
        auth = next
    }

    // Clear active authorization before any fallible Keychain write.
    // Keep the old token solely for the idempotent revoke endpoint.
    private func suspendGrant() throws {
        if let auth { unsavedRevoke = auth.tokens.refresh_token }
        auth = nil
        onLock()
        guard let refresh = unsavedRevoke else { return }
        do {
            try vault.store(Data(refresh.utf8), as: "revoking")
        } catch {
            // Updating an existing item can still work when adding a new one fails.
            try vault.store(JSONEncoder().encode(RevokeOnly(refresh: refresh)), as: "grant")
            unsavedRevoke = nil
            throw SyncError.disk
        }
        unsavedRevoke = nil
        try vault.store(nil, as: "grant")
    }

    func revoke() async throws {
        try suspendGrant()
        let refresh: String
        let record: String
        if let data = try vault.read("revoking"), let token = String(data: data, encoding: .utf8) {
            // A previous attempt may have stopped before deleting the old grant.
            if try vault.read("grant") != nil { try vault.store(nil, as: "grant") }
            refresh = token
            record = "revoking"
        } else if let replacement = try replacementGrant() {
            refresh = replacement.refresh
            record = "grant"
        } else { throw SyncError.locked }
        try await revokeToken(refresh)
        try vault.store(nil, as: record)
    }

    func revokeToken(_ refresh: String) async throws {
        guard refresh.count == 43, Wire.valid(refresh) else { throw SyncError.locked }
        let response = try await form("revoke", ["token": refresh])
        guard let reply = try JSONSerialization.jsonObject(with: response) as? [String:Any],
              reply.isEmpty else { throw SyncError.invalid }
    }

    private func rotate() async throws {
        guard !instance.owner.isEmpty, let old = auth?.tokens, !rotating else { throw SyncError.locked }
        rotating = true
        defer { rotating = false }
        // Remove before submitting. A lost response must never replay this token.
        try suspendGrant()
        try await issue(["grant_type":"refresh_token", "refresh_token":old.refresh_token],
                        allowed: old.scopes, replacing: old)
    }

    func api<T: Decodable>(_ path: String, query: [String:String] = [:], method: String = "GET",
                           body: Data? = nil, version: Int? = nil, expected: Int = 200) async throws -> T {
        var request = URLRequest(url: try instance.endpoint("api/v1/" + path, query))
        request.httpMethod = method
        if let body {
            let key = UUID().uuidString
            try vault.store(Data(key.utf8), as: "last-write")
            request.httpBody = body
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            request.setValue(key, forHTTPHeaderField: "Idempotency-Key")
            if let version { request.setValue("\"\(version)\"", forHTTPHeaderField: "If-Match") }
        }
        var renewed = false
        if let auth, auth.expires <= Date() {
            try await rotate()
            renewed = true
        }
        while let pair = auth?.tokens {
            request.setValue("Bearer " + pair.access_token, forHTTPHeaderField: "Authorization")
            let (data, status) = try await transport(request)
            guard auth?.tokens.access_token == pair.access_token else { throw SyncError.locked }
            if status == 401 {
                if renewed { try suspendGrant(); throw SyncError.locked }
                try await rotate()
                renewed = true
                // A write is never replayed, even on authentication failure.
                guard method == "GET" else { throw SyncError.http(401) }
                continue
            }
            guard status == expected else { throw SyncError.http(status) }
            return try JSONDecoder().decode(T.self, from: data)
        }
        throw SyncError.locked
    }
}
#endif
