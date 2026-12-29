import Foundation

/// Captures `(origin, subjectId, sessionGen)` at request dispatch time.
/// Enforces Red-Team C1 generation isolation across in-flight requests, 401 handling, and cache writes.
public struct SessionScope: Codable, Equatable, Hashable, Sendable {
    public let origin: String
    public let subjectId: String
    public let sessionId: String
    public let sessionGen: UInt64

    public init(origin: String, subjectId: String, sessionId: String, sessionGen: UInt64) {
        self.origin = origin
        self.subjectId = subjectId
        self.sessionId = sessionId
        self.sessionGen = sessionGen
    }

    public var originHash: String { SiteURL.shortSHA256(origin) }
    public var subjectHash: String { SiteURL.shortSHA256(subjectId.lowercased()) }
}

/// Persisted native `lr_app_` session stored exclusively in Keychain (never in caches or UserDefaults).
public struct NativeSessionRecord: Codable, Equatable, Sendable {
    public let site: SiteURL
    public var token: String
    public let sessionId: String
    public let subjectId: String
    public let username: String
    public let platform: String
    public let deviceLabel: String
    public var expiresAt: Date
    public let absoluteExpiresAt: Date
    public var lastRotatedAt: Date
    public var totpEnabled: Bool
    public var remainingRecoveryCodes: Int
    public var reauthExpiresAt: Date?

    public init(
        site: SiteURL,
        token: String,
        sessionId: String,
        subjectId: String,
        username: String,
        platform: String,
        deviceLabel: String,
        expiresAt: Date,
        absoluteExpiresAt: Date,
        lastRotatedAt: Date,
        totpEnabled: Bool,
        remainingRecoveryCodes: Int,
        reauthExpiresAt: Date?
    ) {
        self.site = site
        self.token = token
        self.sessionId = sessionId
        self.subjectId = subjectId
        self.username = username
        self.platform = platform
        self.deviceLabel = deviceLabel
        self.expiresAt = expiresAt
        self.absoluteExpiresAt = absoluteExpiresAt
        self.lastRotatedAt = lastRotatedAt
        self.totpEnabled = totpEnabled
        self.remainingRecoveryCodes = remainingRecoveryCodes
        self.reauthExpiresAt = reauthExpiresAt
    }

    public func isValid(at now: Date = Date()) -> Bool {
        token.hasPrefix("lr_app_") &&
        !sessionId.isEmpty &&
        !subjectId.isEmpty &&
        now < expiresAt &&
        now < absoluteExpiresAt
    }

    public func needsSilentRotation(at now: Date = Date(), interval: TimeInterval = 7 * 24 * 60 * 60) -> Bool {
        guard isValid(at: now) else { return false }
        return now.timeIntervalSince(lastRotatedAt) >= interval
    }

    public func hasActiveReauth(at now: Date = Date(), safetyMargin: TimeInterval = 5) -> Bool {
        guard let reauthExpiresAt else { return false }
        return reauthExpiresAt.timeIntervalSince(now) > safetyMargin
    }
}

public struct NativeAuthProfileDTO: Decodable, Sendable {
    public struct UserDTO: Decodable, Sendable {
        public let id: String
        public let username: String
    }

    public let authenticated: Bool?
    public let username: String
    public let user: UserDTO?
    public let sessionId: String
    public let sessionKind: String?
    public let platform: String?
    public let deviceLabel: String?
    public let expiresAt: String
    public let absoluteExpiresAt: String
    public let reauthExpiresAt: String?
    public let totpEnabled: Bool?
    public let recoveryCodeUsed: Bool?
    public let remainingRecoveryCodes: Int?
    public let token: String?
}

public struct ReauthResponseDTO: Decodable, Sendable {
    public let reauthed: Bool
    public let reauthExpiresAt: String
    public let reauthWindowSeconds: Int
}

public struct ActiveSessionDTO: Decodable, Identifiable, Equatable, Sendable {
    public let id: String
    public let sessionKind: String
    public let platform: String
    public let deviceLabel: String
    public let createdAt: String
    public let lastSeenAt: String?
    public let expiresAt: String
    public let absoluteExpiresAt: String
    public let isCurrent: Bool
}

public struct ActiveSessionsResponseDTO: Decodable, Sendable {
    public let sessions: [ActiveSessionDTO]
}

public struct TOTPStatusDTO: Decodable, Equatable, Sendable {
    public let enabled: Bool
    public let confirmedAt: String?
    public let remainingRecoveryCodes: Int
}

public struct TOTPStartResponseDTO: Decodable, Equatable, Sendable {
    public let enrollmentId: String
    public let secretBase32: String
    public let otpauthUri: String
    public let expiresAt: String
}

public struct TOTPRecoveryResponseDTO: Decodable, Equatable, Sendable {
    public let enabled: Bool
    public let recoveryCodes: [String]
}

public struct TOTPDisableResponseDTO: Decodable, Equatable, Sendable {
    public let enabled: Bool
}

public struct MCPTokenDTO: Decodable, Identifiable, Equatable, Sendable {
    public let legacyFormat: Bool?
    public let id: String
    public let name: String
    public let tokenPrefix: String
    public let scopes: [String]
    public let accountScopes: [String]?
    public let enabled: Bool
    public let status: String
    public let lastUsedAt: String?
    public let expiresAt: String?
    public let revokedAt: String?
    public let createdAt: String
}

public struct MCPTokensResponseDTO: Decodable, Sendable {
    public let tokens: [MCPTokenDTO]
    public let mcpEndpointPath: String?
    public let availableScopes: [String]?
    public let defaultScopes: [String]?
}
