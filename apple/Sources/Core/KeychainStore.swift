import Foundation
import Security

public protocol SessionKeychainStoring: Sendable {
    func load(now: Date) -> NativeSessionRecord?
    func save(_ record: NativeSessionRecord) throws
    func clear()
}

/// Keychain storage for native `lr_app_` sessions.
/// - `kSecAttrService = <bundleId>.native-session`
/// - `kSecAttrAccessible = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly`
/// - Zero App Group (`kSecAttrAccessGroup` intentionally omitted)
/// - Unsigned macOS compatible (no `kSecUseDataProtectionKeychain`)
public final class KeychainSessionStore: SessionKeychainStoring, Sendable {
    private let service: String
    private let legacyWebService: String

    public init(bundleIdentifier: String? = Bundle.main.bundleIdentifier) {
        self.service = Self.nativeSessionService(bundleIdentifier: bundleIdentifier)
        self.legacyWebService = Self.legacyWebSessionService(bundleIdentifier: bundleIdentifier)
    }

    public static func nativeSessionService(bundleIdentifier: String?) -> String {
        guard let id = bundleIdentifier?.trimmingCharacters(in: .whitespacesAndNewlines),
              !id.isEmpty else {
            return "org.example.letterroost.native-session"
        }
        return id + ".native-session"
    }

    public static func legacyWebSessionService(bundleIdentifier: String?) -> String {
        guard let id = bundleIdentifier?.trimmingCharacters(in: .whitespacesAndNewlines),
              !id.isEmpty else {
            return "org.example.letterroost.websession"
        }
        return id + ".websession"
    }

    private func query(for serviceName: String) -> [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: serviceName,
            kSecAttrAccount as String: "active"
        ]
    }

    public func load(now: Date = Date()) -> NativeSessionRecord? {
        var q = query(for: service)
        q[kSecReturnData as String] = true
        var result: CFTypeRef?
        guard SecItemCopyMatching(q as CFDictionary, &result) == errSecSuccess,
              let data = result as? Data,
              let saved = try? JSONDecoder().decode(NativeSessionRecord.self, from: data),
              saved.isValid(at: now),
              let reparsed = try? SiteURL(saved.site.base.absoluteString),
              reparsed.base == saved.site.base,
              reparsed.origin == saved.site.origin else {
            return nil
        }
        return saved
    }

    public func save(_ record: NativeSessionRecord) throws {
        var item = query(for: service)
        item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        item[kSecValueData as String] = try JSONEncoder().encode(record)
        SecItemDelete(query(for: service) as CFDictionary)
        let status = SecItemAdd(item as CFDictionary, nil)
        guard status == errSecSuccess else {
            throw APIError.storageFailure
        }
    }

    public func clear() {
        SecItemDelete(query(for: service) as CFDictionary)
        SecItemDelete(query(for: legacyWebService) as CFDictionary)
    }
}

/// Thread-safe in-memory Keychain double for deterministic unit testing.
public final class InMemoryKeychainStore: SessionKeychainStoring, @unchecked Sendable {
    private let lock = NSLock()
    private var stored: NativeSessionRecord?

    public init(initial: NativeSessionRecord? = nil) {
        self.stored = initial
    }

    public func load(now: Date = Date()) -> NativeSessionRecord? {
        lock.lock()
        defer { lock.unlock() }
        guard let stored, stored.isValid(at: now) else { return nil }
        return stored
    }

    public func save(_ record: NativeSessionRecord) throws {
        lock.lock()
        defer { lock.unlock() }
        stored = record
    }

    public func clear() {
        lock.lock()
        defer { lock.unlock() }
        stored = nil
    }
}
