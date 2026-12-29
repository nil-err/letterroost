import CryptoKit
import Foundation

public struct SiteURL: Codable, Equatable, Hashable, Sendable {
    public let base: URL
    public let origin: String

    public init(_ address: String) throws {
        var text = address.trimmingCharacters(in: .whitespacesAndNewlines)
        if !text.contains("://") {
            text = "https://" + text
        }
        guard var parts = URLComponents(string: text),
              parts.scheme?.lowercased() == "https",
              let host = parts.host, !host.isEmpty,
              parts.user == nil, parts.password == nil,
              parts.query == nil, parts.fragment == nil,
              (1...65535).contains(parts.port ?? 443),
              !text.contains("\\"),
              Self.isSafePath(parts.percentEncodedPath) else {
            throw APIError.invalidAddress
        }
        parts.scheme = "https"
        parts.host = host.lowercased()
        if parts.port == 443 {
            parts.port = nil
        }
        if !parts.percentEncodedPath.hasSuffix("/") {
            parts.percentEncodedPath += "/"
        }
        guard let normalizedBase = parts.url else {
            throw APIError.invalidAddress
        }
        var originParts = parts
        originParts.path = ""
        guard let authority = originParts.url else {
            throw APIError.invalidAddress
        }
        self.base = normalizedBase
        self.origin = authority.absoluteString
    }

    public static func isSafePath(_ path: String) -> Bool {
        path.split(separator: "/").allSatisfy { segment in
            guard let decoded = String(segment).removingPercentEncoding else { return false }
            return decoded != "." && decoded != ".." && !decoded.contains("/") && !decoded.contains("\\")
        }
    }

    public var originHash: String {
        Self.shortSHA256(origin)
    }

    public static func shortSHA256(_ value: String) -> String {
        let digest = SHA256.hash(data: Data(value.utf8))
        return digest.prefix(8).map { String(format: "%02x", $0) }.joined()
    }

    public func contains(_ url: URL) -> Bool {
        guard let parts = URLComponents(url: url, resolvingAgainstBaseURL: true),
              parts.scheme?.lowercased() == "https",
              parts.user == nil, parts.password == nil,
              url.host?.lowercased() == base.host?.lowercased(),
              (url.port ?? 443) == (base.port ?? 443),
              Self.isSafePath(parts.percentEncodedPath) else {
            return false
        }
        return parts.percentEncodedPath.hasPrefix(base.path(percentEncoded: true))
    }

    public func matchesOrigin(of url: URL) -> Bool {
        guard let parts = URLComponents(url: url, resolvingAgainstBaseURL: true),
              parts.scheme?.lowercased() == "https",
              let host = parts.host?.lowercased(), !host.isEmpty,
              parts.user == nil, parts.password == nil else {
            return false
        }
        var check = URLComponents()
        check.scheme = "https"
        check.host = host
        if let port = parts.port, port != 443 {
            check.port = port
        }
        return check.url?.absoluteString == origin
    }

    public func api(_ path: String) throws -> URL {
        guard path.hasPrefix("/api/"),
              let relative = URLComponents(string: path),
              relative.fragment == nil,
              Self.isSafePath(relative.percentEncodedPath),
              let url = URL(string: String(path.dropFirst()), relativeTo: base)?.absoluteURL,
              contains(url),
              matchesOrigin(of: url) else {
            throw APIError.invalidAddress
        }
        return url
    }
}

public func mailSegment(_ value: String) -> String {
    let allowed = CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_~.")
    return value.addingPercentEncoding(withAllowedCharacters: allowed) ?? ""
}

public enum RFC3339Date: Sendable {
    public static func parse(_ raw: String?) -> Date? {
        guard let raw else { return nil }
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }
        let fractional = Date.ISO8601FormatStyle(includingFractionalSeconds: true)
        if let date = try? fractional.parse(trimmed) {
            return date
        }
        let whole = Date.ISO8601FormatStyle(includingFractionalSeconds: false)
        return try? whole.parse(trimmed)
    }

    public static func format(_ date: Date) -> String {
        date.formatted(Date.ISO8601FormatStyle(includingFractionalSeconds: false))
    }
}
