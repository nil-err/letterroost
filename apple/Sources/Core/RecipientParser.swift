import Foundation

public struct RecipientToken: Identifiable, Hashable, Codable, Sendable {
    public let id: UUID
    public let raw: String
    public let displayName: String?
    public let address: String
    public let isValid: Bool

    public init(id: UUID = UUID(), raw: String, displayName: String?, address: String, isValid: Bool) {
        self.id = id
        self.raw = raw
        self.displayName = displayName
        self.address = address
        self.isValid = isValid
    }

    public var chipLabel: String {
        if let displayName, !displayName.isEmpty {
            return displayName
        }
        return address.isEmpty ? raw : address
    }

    public var formatted: String {
        guard isValid else { return raw }
        return MailAddress(address: address, name: displayName).formatted
    }
}

public enum RecipientParser: Sendable {
    /// Quote-aware address list splitter. Preserves commas/semicolons inside quoted display names,
    /// e.g. `"Chen, Li" <li@example.org>, bob@example.org`.
    public static func split(_ line: String) -> [String] {
        var items = [String]()
        var part = ""
        var quoted = false
        var escaped = false
        for char in line {
            if !quoted && (",;，；".contains(char) || char.isNewline) {
                items.append(part)
                part = ""
                continue
            }
            if !escaped && char == "\"" {
                quoted.toggle()
            }
            escaped = quoted && !escaped && char == "\\"
            part.append(char)
        }
        items.append(part)
        return items
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
    }

    public static func isValidEmail(_ address: String) -> Bool {
        let trimmed = address.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty,
              !trimmed.contains(where: { $0.isWhitespace || $0.isNewline }),
              !trimmed.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }) else {
            return false
        }
        let parts = trimmed.split(separator: "@", omittingEmptySubsequences: false)
        guard parts.count == 2,
              !parts[0].isEmpty,
              !parts[1].isEmpty,
              !parts[1].hasPrefix("."),
              !parts[1].hasSuffix(".") else {
            return false
        }
        return true
    }

    public static func parseOne(_ rawInput: String) -> RecipientToken {
        let raw = rawInput.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !raw.isEmpty else {
            return RecipientToken(raw: raw, displayName: nil, address: "", isValid: false)
        }

        // Check RFC 5322 `"Name" <addr@example.org>` or `Name <addr@example.org>`.
        if let open = raw.lastIndex(of: "<"),
           let close = raw.lastIndex(of: ">"),
           open < close,
           raw[raw.index(after: close)...].trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            let addr = String(raw[raw.index(after: open)..<close]).trimmingCharacters(in: .whitespacesAndNewlines)
            var name = String(raw[..<open]).trimmingCharacters(in: .whitespacesAndNewlines)
            if name.hasPrefix("\"") && name.hasSuffix("\"") && name.count >= 2 {
                name = String(name.dropFirst().dropLast())
                    .replacingOccurrences(of: "\\\"", with: "\"")
                    .replacingOccurrences(of: "\\\\", with: "\\")
            }
            let display = name.isEmpty ? nil : name
            return RecipientToken(raw: raw, displayName: display, address: addr, isValid: isValidEmail(addr))
        }

        return RecipientToken(raw: raw, displayName: nil, address: raw, isValid: isValidEmail(raw))
    }

    public static func parseList(_ line: String) -> [RecipientToken] {
        split(line).map { parseOne($0) }
    }

    public static func join(_ tokens: [RecipientToken]) -> String {
        tokens.map(\.formatted).joined(separator: ", ")
    }
}

public enum HTMLToPlainText: Sendable {
    public static func convert(_ html: String) -> String {
        guard !html.isEmpty else { return "" }
        var text = html

        // Strip head, style, and script blocks completely.
        let dropBlocks = [
            #"(?is)<head\b[^>]*>.*?</head>"#,
            #"(?is)<style\b[^>]*>.*?</style>"#,
            #"(?is)<script\b[^>]*>.*?</script>"#,
            #"(?is)<!--.*?-->"#
        ]
        for pattern in dropBlocks {
            text = text.replacingOccurrences(of: pattern, with: "", options: .regularExpression)
        }

        // Convert structural tags to newlines.
        text = text.replacingOccurrences(of: #"(?i)<br\s*/?>"#, with: "\n", options: .regularExpression)
        text = text.replacingOccurrences(of: #"(?i)</(p|div|li|tr|h[1-6]|blockquote)>"#, with: "\n", options: .regularExpression)
        text = text.replacingOccurrences(of: #"(?i)<li\b[^>]*>"#, with: "• ", options: .regularExpression)

        // Strip all remaining tags.
        text = text.replacingOccurrences(of: #"(?s)<[^>]+>"#, with: "", options: .regularExpression)

        // Decode common HTML entities.
        text = decodeEntities(text)

        // Normalize whitespace lines.
        let lines = text
            .replacingOccurrences(of: "\r\n", with: "\n")
            .replacingOccurrences(of: "\r", with: "\n")
            .components(separatedBy: "\n")
            .map { $0.trimmingCharacters(in: CharacterSet(charactersIn: " \t")) }

        var collapsed: [String] = []
        var blankRun = 0
        for line in lines {
            if line.isEmpty {
                blankRun += 1
                if blankRun <= 2 {
                    collapsed.append("")
                }
            } else {
                blankRun = 0
                collapsed.append(line)
            }
        }
        return collapsed.joined(separator: "\n").trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private static func decodeEntities(_ input: String) -> String {
        var s = input
        let named: [(String, String)] = [
            ("&nbsp;", " "),
            ("&quot;", "\""),
            ("&#39;", "'"),
            ("&apos;", "'"),
            ("&lt;", "<"),
            ("&gt;", ">"),
            ("&amp;", "&")
        ]
        for (entity, replacement) in named {
            s = s.replacingOccurrences(of: entity, with: replacement)
        }
        // Numeric decimal and hex entities.
        guard let regex = try? NSRegularExpression(pattern: #"&#(x[0-9a-fA-F]+|[0-9]+);"#) else {
            return s
        }
        let ns = s as NSString
        let matches = regex.matches(in: s, range: NSRange(location: 0, length: ns.length))
        guard !matches.isEmpty else { return s }
        var output = s
        for match in matches.reversed() {
            let token = ns.substring(with: match.range(at: 1))
            let scalarValue: UInt32?
            if token.lowercased().hasPrefix("x") {
                scalarValue = UInt32(token.dropFirst(), radix: 16)
            } else {
                scalarValue = UInt32(token, radix: 10)
            }
            if let scalarValue, let scalar = UnicodeScalar(scalarValue),
               let swiftRange = Range(match.range, in: output) {
                output.replaceSubrange(swiftRange, with: String(scalar))
            }
        }
        return output
    }
}
