import Foundation

public struct InlineImageResolution: Equatable, Sendable {
    public let messageID: String
    public let attachmentID: String
    public let mimeType: String
    public let apiPath: String

    public init(messageID: String, attachmentID: String, mimeType: String, apiPath: String) {
        self.messageID = messageID
        self.attachmentID = attachmentID
        self.mimeType = mimeType
        self.apiPath = apiPath
    }
}

public enum InlineImagePolicy: Sendable {
    public static let scheme = "lr-inline"
    public static let maxSingleImageBytes: Int64 = 5 * 1024 * 1024
    public static let maxTotalBytes: Int64 = 8 * 1024 * 1024
    public static let maxImages: Int = 24

    public static let safeInlineImageTypes: Set<String> = [
        "image/png", "image/jpeg", "image/jpg", "image/gif", "image/webp"
    ]

    public static func isSafeMIME(_ raw: String?) -> Bool {
        guard let raw else { return false }
        let ct = raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        return safeInlineImageTypes.contains(ct)
    }

    /// Rewrites `./api/messages/{msgID}/attachments/{attID}?inline=1` references into
    /// `lr-inline://message/{msgID}/attachment/{attID}` ONLY for attachments belonging to `mail.id`
    /// that pass MIME and single-size allowlists. Eliminates second-pass HTML reload flicker.
    public static func rewriteInlineImageSources(in html: String, for mail: MailItem) -> String {
        guard !html.isEmpty, let attachments = mail.attachments, !attachments.isEmpty else {
            return html
        }
        var result = html
        let segMsg = mailSegment(mail.id)
        for att in attachments {
            let segAtt = mailSegment(att.id)
            let relSrc = "./api/messages/\(segMsg)/attachments/\(segAtt)?inline=1"
            guard result.contains(relSrc) else { continue }
            if isSafeMIME(att.contentType), att.size > 0, att.size <= maxSingleImageBytes {
                let customURL = "\(scheme)://message/\(segMsg)/attachment/\(segAtt)"
                result = result.replacingOccurrences(of: relSrc, with: customURL)
            } else {
                result = result.replacingOccurrences(of: relSrc, with: "")
            }
        }
        return result
    }

    /// Validates an incoming `lr-inline://message/<msgID>/attachment/<attID>` request against
    /// the current message ID and attachment allowlist.
    public static func validateRequest(
        url: URL,
        expectedMessageID: String,
        attachments: [MailItem.Attachment]
    ) -> InlineImageResolution? {
        guard url.scheme?.lowercased() == scheme,
              url.host?.lowercased() == "message" else {
            return nil
        }
        let parts = url.pathComponents.filter { $0 != "/" }
        guard parts.count == 3,
              parts[1] == "attachment" else {
            return nil
        }
        let msgID = parts[0]
        let attID = parts[2]
        guard msgID == expectedMessageID,
              let att = attachments.first(where: { $0.id == attID }),
              isSafeMIME(att.contentType),
              att.size > 0,
              att.size <= maxSingleImageBytes else {
            return nil
        }
        let ct = (att.contentType ?? "").trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let apiPath = "/api/messages/\(mailSegment(msgID))/attachments/\(mailSegment(attID))?inline=1"
        return InlineImageResolution(messageID: msgID, attachmentID: attID, mimeType: ct, apiPath: apiPath)
    }
}

/// Token representing an atomically reserved slot + byte budget in `InlineImageBudget`.
public struct InlineImageReservation: Equatable, Hashable, Sendable {
    public let id: UUID
    public let attachmentID: String
    public let reservedBytes: Int64

    public init(id: UUID = UUID(), attachmentID: String, reservedBytes: Int64) {
        self.id = id
        self.attachmentID = attachmentID
        self.reservedBytes = reservedBytes
    }
}

/// Thread-safe cumulative budget tracker for inline `lr-inline://` images in a single message render.
/// P1-7 fix: Atomically reserves count + byte slots BEFORE starting network downloads,
/// releases reservations on cancel/failure, and enforces strict actual-byte caps on commit.
public final class InlineImageBudget: @unchecked Sendable {
    private let lock = NSLock()
    private let maxSingleBytes: Int64
    private let maxTotalBytes: Int64
    private let maxCount: Int
    private var committedBytes: Int64 = 0
    private var committedCount: Int = 0
    private var reservedBytes: Int64 = 0
    private var reservedCount: Int = 0
    private var activeReservations: [UUID: InlineImageReservation] = [:]
    private var cachedByAttachmentID: [String: (Data, String)] = [:]

    public init(
        maxSingleBytes: Int64 = InlineImagePolicy.maxSingleImageBytes,
        maxTotalBytes: Int64 = InlineImagePolicy.maxTotalBytes,
        maxCount: Int = InlineImagePolicy.maxImages
    ) {
        self.maxSingleBytes = maxSingleBytes
        self.maxTotalBytes = maxTotalBytes
        self.maxCount = maxCount
    }

    public func cached(attachmentID: String) -> (Data, String)? {
        lock.lock()
        defer { lock.unlock() }
        return cachedByAttachmentID[attachmentID]
    }

    /// Atomically reserves a slot and estimated byte budget BEFORE initiating a download.
    /// Returns `nil` immediately if single-image size, total bytes (committed + reserved), or total count would exceed caps.
    public func tryReserve(attachmentID: String, estimatedBytes: Int64) -> InlineImageReservation? {
        lock.lock()
        defer { lock.unlock() }
        guard estimatedBytes > 0,
              estimatedBytes <= maxSingleBytes,
              committedCount + reservedCount < maxCount,
              committedBytes + reservedBytes + estimatedBytes <= maxTotalBytes else {
            return nil
        }
        let token = InlineImageReservation(attachmentID: attachmentID, reservedBytes: estimatedBytes)
        activeReservations[token.id] = token
        reservedBytes += estimatedBytes
        reservedCount += 1
        return token
    }

    /// Releases an unfinalized reservation (idempotent; safe to call on cancel, stop, or network failure).
    public func release(_ reservation: InlineImageReservation) {
        lock.lock()
        defer { lock.unlock() }
        guard let removed = activeReservations.removeValue(forKey: reservation.id) else { return }
        reservedBytes = max(0, reservedBytes - removed.reservedBytes)
        reservedCount = max(0, reservedCount - 1)
    }

    /// Finalizes a reservation using actual downloaded bytes, strictly enforcing single-image and cumulative caps.
    public func finalize(_ reservation: InlineImageReservation, data: Data, mimeType: String) -> Bool {
        lock.lock()
        defer { lock.unlock() }
        guard let removed = activeReservations.removeValue(forKey: reservation.id) else {
            return false
        }
        reservedBytes = max(0, reservedBytes - removed.reservedBytes)
        reservedCount = max(0, reservedCount - 1)

        let actualSize = Int64(data.count)
        guard actualSize > 0,
              actualSize <= maxSingleBytes,
              committedCount < maxCount,
              committedBytes + actualSize <= maxTotalBytes else {
            return false
        }
        committedBytes += actualSize
        committedCount += 1
        cachedByAttachmentID[reservation.attachmentID] = (data, mimeType)
        return true
    }

    /// Direct commit helper (reserves + finalizes atomically for already-fetched bytes).
    public func commit(attachmentID: String, data: Data, mimeType: String) -> Bool {
        guard let reservation = tryReserve(attachmentID: attachmentID, estimatedBytes: Int64(data.count)) else {
            return false
        }
        return finalize(reservation, data: data, mimeType: mimeType)
    }

    public var snapshot: (usedBytes: Int64, loadedCount: Int, reservedBytes: Int64, reservedCount: Int) {
        lock.lock()
        defer { lock.unlock() }
        return (committedBytes, committedCount, reservedBytes, reservedCount)
    }
}

public enum HTMLTemplateBuilder: Sendable {
    public static let maxInlineHeight: CGFloat = 24_000
    public static let iosOverflowViewportHeight: CGFloat = 720
    public static let macOverflowViewportHeight: CGFloat = 800

    public static func containsRemoteImages(_ html: String?) -> Bool {
        guard let html, !html.isEmpty else { return false }
        return html.range(
            of: #"<img\b[^>]*\bsrc\s*=\s*["']?(https?:)?//"#,
            options: [.regularExpression, .caseInsensitive]
        ) != nil
    }

    /// Builds a strict Light Reading Paper HTML wrapper (`color-scheme: light only`, fixed `#FFFFFF` / `#101828`)
    /// with strict CSP blocking all scripts and optionally allowing `lr-inline:` and remote images.
    public static func wrapLightReadingPaper(
        body: String,
        allowInlineScheme: Bool = true,
        allowRemoteImages: Bool = false
    ) -> String {
        var imgSources = ["data:"]
        if allowInlineScheme {
            imgSources.append("\(InlineImagePolicy.scheme):")
        }
        if allowRemoteImages {
            imgSources.append("https:")
            imgSources.append("http:")
        }
        let csp = "default-src 'none'; img-src \(imgSources.joined(separator: " ")); style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'"
        return """
        <!doctype html>
        <html>
        <head>
        <meta charset="utf-8">
        <meta http-equiv="Content-Security-Policy" content="\(csp)">
        <meta name="viewport" content="width=device-width, initial-scale=1">
        <style>
          :root { color-scheme: light only; }
          html, body {
            margin: 0;
            padding: 0;
            background: #ffffff !important;
            color: #101828;
            font: -apple-system-body;
            line-height: 1.62;
            -webkit-text-size-adjust: 100%;
            overflow-wrap: anywhere;
            word-break: break-word;
          }
          a { color: #1d4ed8; }
          img { max-width: 100%; height: auto; }
          pre, code { white-space: pre-wrap; max-width: 100%; }
          blockquote {
            margin: 8px 0;
            padding-left: 12px;
            border-left: 3px solid #d0d5dd;
            color: #475467;
          }
          table { border-collapse: collapse; }
        </style>
        </head>
        <body>\(body)</body>
        </html>
        """
    }
}
