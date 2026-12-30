import Foundation

/// Validates Sparkle 2 self-update configuration injected via Info.plist (`SUFeedURL` & `SUPublicEDKey`).
/// Open-source / community builds leave both empty and stay inert without crashing or prompting.
public struct SparkleUpdateConfiguration: Equatable, Sendable {
    public let feedURL: URL
    public let publicEDKey: String

    public init(feedURL: URL, publicEDKey: String) {
        self.feedURL = feedURL
        self.publicEDKey = publicEDKey
    }

    public static func validate(
        feedURLString: String?,
        publicEDKeyString: String?
    ) -> SparkleUpdateConfiguration? {
        guard let rawFeed = feedURLString?.trimmingCharacters(in: .whitespacesAndNewlines),
              let rawKey = publicEDKeyString?.trimmingCharacters(in: .whitespacesAndNewlines),
              !rawFeed.isEmpty,
              !rawKey.isEmpty,
              !rawFeed.contains("$("),
              !rawKey.contains("$(") else {
            return nil
        }

        guard let components = URLComponents(string: rawFeed),
              components.scheme?.lowercased() == "https",
              components.user == nil,
              components.password == nil,
              let host = components.host?.trimmingCharacters(in: CharacterSet(charactersIn: ".")).lowercased(),
              !host.isEmpty,
              !isPlaceholderHost(host),
              let feedURL = components.url else {
            return nil
        }

        guard let decodedKey = Data(base64Encoded: rawKey), decodedKey.count == 32 else {
            return nil
        }

        return SparkleUpdateConfiguration(feedURL: feedURL, publicEDKey: rawKey)
    }

    private static func isPlaceholderHost(_ host: String) -> Bool {
        if host == "example" || host == "invalid" || host == "localhost" {
            return true
        }
        let blockedSuffixes = [
            ".example",
            ".invalid",
            ".localhost",
            ".example.com",
            ".example.org",
            ".example.net"
        ]
        if host == "example.com" || host == "example.org" || host == "example.net" {
            return true
        }
        return blockedSuffixes.contains(where: { host.hasSuffix($0) })
    }
}
