import Foundation

struct Content: Equatable, Codable {
    var to = ""
    var cc = ""
    var bcc = ""
    var subject = ""
    var body = ""

    // Deliberately limited to plain ASCII dot-atom addresses and DNS names.
    static func validList(_ input: String, required: Bool = false) -> Bool {
        if input.isEmpty { return !required }
        let pattern = #"\A[A-Za-z0-9_+%-]+(?:\.[A-Za-z0-9_+%-]+)*@[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)+\z"#
        return input.components(separatedBy: ",").allSatisfy {
            let address = $0.trimmingCharacters(in: CharacterSet(charactersIn: " "))
            return address.utf8.count <= 254 && address.prefix(while: { $0 != "@" }).utf8.count <= 64
                && address.range(of: pattern, options: .regularExpression) != nil
        }
    }

    static func safe(_ value: String, multiline: Bool = false) -> Bool {
        value.unicodeScalars.allSatisfy {
            if multiline && ($0 == "\n" || $0 == "\r" || $0 == "\t") { return true }
            return !CharacterSet.controlCharacters.contains($0) && !CharacterSet.newlines.contains($0)
                && !$0.properties.isBidiControl
        }
    }

    var canSubmit: Bool {
        Self.validList(to, required: true) && Self.validList(cc) && Self.validList(bcc)
            && Self.safe(subject) && Self.safe(body, multiline: true)
    }
}

enum Mailto {
    static let sample = "mailto:a@example.org,b@example.org?cc=c@example.org&bcc=d@example.org&subject=%E5%8F%96%E4%B9%A6&body=%E4%BD%A0%E5%A5%BD%0D%0AA%2BB"

    static func parse(_ raw: String) -> Content? {
        guard raw.utf8.count <= 32768, raw.prefix(7).lowercased() == "mailto:",
              !raw.contains("#"), Content.safe(raw) else { return nil }
        // Split before decoding. A plus is literal, and decoded delimiters never become headers.
        let parts = raw.dropFirst(7).split(separator: "?", maxSplits: 1, omittingEmptySubsequences: false)
        guard let first = parts.first, let path = String(first).removingPercentEncoding,
              Content.validList(path) else { return nil }
        var fields = [String: String]()
        if !path.isEmpty { fields["to"] = path }
        if parts.count == 2 {
            for item in parts[1].split(separator: "&", omittingEmptySubsequences: false) {
                let pair = item.split(separator: "=", maxSplits: 1, omittingEmptySubsequences: false)
                guard pair.count == 2 else { return nil }
                let key = pair[0].lowercased()
                guard ["to", "cc", "bcc", "subject", "body"].contains(key), fields[key] == nil,
                      let value = String(pair[1]).removingPercentEncoding,
                      Content.safe(value, multiline: key == "body") else { return nil }
                if ["to", "cc", "bcc"].contains(key), !Content.validList(value) { return nil }
                fields[key] = value
            }
        }
        return Content(to: fields["to"] ?? "", cc: fields["cc"] ?? "", bcc: fields["bcc"] ?? "",
                       subject: fields["subject"] ?? "", body: fields["body"] ?? "")
    }
}
