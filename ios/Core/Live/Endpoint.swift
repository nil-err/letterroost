#if canImport(CryptoKit) && canImport(Security)
import Foundation
import CryptoKit
import Security

// Accept a DNS origin and an optional proxy prefix.
// Require canonical spelling so Keychain namespaces cannot alias a different path.
struct Instance {
    let base: String
    let owner: String
    let personal: Bool
    private(set) var account: String?

    init(base: String, owner: String, personal: Bool = false) throws {
        guard !owner.isEmpty else { throw SyncError.invalid }
        try self.init(address: base, owner: owner, personal: personal)
    }

    private init(address base: String, owner: String, personal: Bool) throws {
        guard let url = URLComponents(string: base), url.scheme == "https",
              let host = url.host, host == host.lowercased(), host.count <= 253,
              host.split(separator: ".").allSatisfy({ $0.count <= 63 }),
              host.range(of: #"\A(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,63}\z"#,
                         options: .regularExpression) != nil,
              !host.hasSuffix(".localhost"), !host.hasSuffix(".local"),
              (1...65535).contains(url.port ?? 443),
              url.path == "/" || (url.path.hasSuffix("/") && !url.path.contains("//") &&
                url.path.dropFirst().dropLast().split(separator: "/", omittingEmptySubsequences: false)
                    .allSatisfy({ Wire.valid(String($0)) })),
              base == "https://" + host + (url.port.map { ":\($0)" } ?? "") + url.path else { throw SyncError.invalid }
        if !owner.isEmpty {
            guard owner.utf8.count <= 254, let local = owner.split(separator: "@").first,
              local.count <= 64, !local.hasPrefix("."), !local.hasSuffix("."), !owner.contains(".."),
              owner.split(separator: "@").last?.split(separator: ".").allSatisfy({
                  $0.count <= 63 && !$0.hasPrefix("-") && !$0.hasSuffix("-")
              }) == true,
              owner.range(of: #"\A[A-Za-z0-9._+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,63}\z"#,
                          options: .regularExpression) != nil else { throw SyncError.invalid }
        }
        self.personal = personal
        self.base = base
        self.owner = owner
    }

    static func unbound(base: String) throws -> Instance {
        var address = base.trimmingCharacters(in: .whitespacesAndNewlines)
        if !address.hasSuffix("/") { address += "/" }
        let site = try Instance(address: address, owner: "", personal: true)
        if var parts = URLComponents(string: address), parts.port == 443 {
            parts.port = nil
            return try Instance(address: parts.string ?? "", owner: "", personal: true)
        }
        return site
    }

    static func personalSite(base: String, owner: String, account: String? = nil) throws -> Instance {
        var site = try Instance(base: unbound(base: base).base,
                                owner: owner.trimmingCharacters(in: .whitespacesAndNewlines), personal: true)
        if let account, !Wire.valid(account) { throw SyncError.invalid }
        site.account = account
        return site
    }

    func endpoint(_ path: String, _ query: [String:String] = [:]) throws -> URL {
        guard !path.isEmpty, path == ".well-known/mailhub" ||
                path.split(separator: "/", omittingEmptySubsequences: false).allSatisfy({ Wire.valid(String($0)) }),
              var parts = URLComponents(string: base + path) else { throw SyncError.invalid }
        if !query.isEmpty {
            parts.queryItems = query.map { URLQueryItem(name: $0.key, value: $0.value) }
        }
        guard let url = parts.url, url.absoluteString.hasPrefix(base) else { throw SyncError.invalid }
        return url
    }
}

struct LiveOptions {
    let capabilities: Set<String>
    var draft: Bool { capabilities.contains("drafts") }
    var send: Bool { draft && capabilities.contains("send") }

    // The personal service enables upstream INBOX and send together. The lab
    // also advertises send, but has raw and only a local mailbox.
    var upstream: Bool {
        send && capabilities == ["sync", "pairing", "drafts", "send"]
    }

    func scopes(_ requested: Set<String>, personal: Bool) -> Set<String> {
        var result: Set<String> = ["mail.read"]
        if !personal && requested.contains("mail.modify") { result.insert("mail.modify") }
        if draft && requested.contains("mail.draft") {
            result.insert("mail.draft")
            if send && requested.contains("mail.send") { result.insert("mail.send") }
        }
        return result
    }
}

struct ServiceInfo: Decodable {
    let versions, capabilities: [String]
    let api, authorize, token, revoke: String
    var supported: Bool {
        versions.contains("v1") && api == "api/v1/" && authorize == "oauth/authorize" &&
        token == "oauth/token" && revoke == "oauth/revoke"
    }
}

private extension Data {
    var url64: String {
        base64EncodedString().replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
    }
}

struct Login {
    static let client = "letterroost-ios"
    static let callback = "letterroost-ios://oauth/callback"
    let state, verifier: String
    let scopes: Set<String>
    private var consumed = false

    init(scopes: Set<String>) throws {
        func nonce() throws -> String {
            var bytes = [UInt8](repeating: 0, count: 32)
            guard SecRandomCopyBytes(kSecRandomDefault, 32, &bytes) == errSecSuccess else { throw SyncError.invalid }
            return Data(bytes).url64
        }
        self.scopes = scopes.union(["mail.read"])
        state = try nonce()
        verifier = try nonce()
    }

    static func challenge(_ verifier: String) -> String {
        Data(SHA256.hash(data: Data(verifier.utf8))).url64
    }

    func authorize(_ instance: Instance) throws -> URL {
        try instance.endpoint("oauth/authorize", [
            "response_type": "code", "client_id": Self.client, "redirect_uri": Self.callback,
            "state": state, "scope": scopes.sorted().joined(separator: " "),
            "code_challenge_method": "S256", "code_challenge": Self.challenge(verifier)
        ])
    }

    mutating func exchange(_ url: URL) throws -> [String:String] {
        guard !consumed else { throw SyncError.invalid }
        consumed = true
        guard url.absoluteString.hasPrefix(Self.callback + "?"), url.fragment == nil,
              let items = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems,
              items.count == 2, items.first(where: { $0.name == "state" })?.value == state,
              let code = items.first(where: { $0.name == "code" })?.value,
              code.count == 43, Wire.valid(code) else { throw SyncError.invalid }
        return ["grant_type": "authorization_code", "code": code, "redirect_uri": Self.callback,
                "code_verifier": verifier]
    }
}
#endif
