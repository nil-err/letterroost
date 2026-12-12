#if canImport(CryptoKit) && canImport(Security)
import Foundation

struct Settings {
    let vault: Vault
    private struct Saved: Codable {
        let base, owner: String
        let account: String?
    }

    func load() throws -> Instance? {
        guard let data = try vault.read("personal") else { return nil }
        let saved = try JSONDecoder().decode(Saved.self, from: data)
        return try Instance.personalSite(base: saved.base, owner: saved.owner, account: saved.account)
    }

    func save(_ site: Instance) throws {
        guard site.personal, !site.owner.isEmpty else { throw SyncError.invalid }
        try vault.store(JSONEncoder().encode(Saved(base: site.base, owner: site.owner, account: site.account)), as: "personal")
    }
}

// Before accounts identifies the owner, only a revocation record may survive a crash.
struct PendingLogin: Codable {
    let base, refresh: String
}

extension Settings {
    func pending() throws -> PendingLogin? {
        guard let data = try vault.read("binding") else { return nil }
        return try JSONDecoder().decode(PendingLogin.self, from: data)
    }

    func stage(_ login: PendingLogin?) throws {
        try vault.store(try login.map { try JSONEncoder().encode($0) }, as: "binding")
    }
}

final class TemporaryGrant: Vault {
    private var grant: Data?
    func read(_ name: String) throws -> Data? { name == "grant" ? grant : nil }
    func store(_ data: Data?, as name: String) throws {
        guard name == "grant" else { throw SyncError.locked }
        grant = data
    }
}
#endif
