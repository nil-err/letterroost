import Foundation

/// Deterministic 32-bit FNV-1a hashing for sender avatar colors (10-color palette) and account color dots.
public enum AvatarHash: Sendable {
    private static let fnvOffsetBasis: UInt32 = 2_166_136_261
    private static let fnvPrime: UInt32 = 16_777_619

    public static func fnv1a32(_ input: String) -> UInt32 {
        let normalized = input.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        var hash = fnvOffsetBasis
        for byte in normalized.utf8 {
            hash ^= UInt32(byte)
            hash = hash &* fnvPrime
        }
        return hash
    }

    public static func paletteIndex(for key: String, count: Int = 10) -> Int {
        guard count > 0 else { return 0 }
        return Int(fnv1a32(key) % UInt32(count))
    }

    public static func accountDotIndex(for accountID: String) -> Int {
        paletteIndex(for: accountID, count: 8)
    }

    public static func initials(for rawDisplayName: String) -> String {
        var name = rawDisplayName.trimmingCharacters(in: .whitespacesAndNewlines)
        if name.hasPrefix("致 ") {
            name = String(name.dropFirst(2)).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        // Strip leading quotes, brackets, and punctuation.
        while let first = name.unicodeScalars.first,
              CharacterSet.punctuationCharacters.union(.symbols).union(.whitespaces).contains(first) {
            name.removeFirst()
        }
        guard let firstChar = name.first else { return "" }

        // CJK Unified Ideographs / Kana / Hangul -> single first character.
        if let scalar = firstChar.unicodeScalars.first, isCJKOrKana(scalar) {
            return String(firstChar)
        }

        // Latin / alphabetic multi-word -> first + last word initials.
        let words = name
            .split(whereSeparator: { $0.isWhitespace || $0 == "." || $0 == "_" || $0 == "-" })
            .map(String.init)
            .filter { !$0.isEmpty }
        if words.count >= 2,
           let a = words.first?.first, a.isLetter,
           let b = words.last?.first, b.isLetter {
            return String([a, b]).uppercased()
        }
        if firstChar.isLetter || firstChar.isNumber {
            return String(firstChar).uppercased()
        }
        return ""
    }

    private static func isCJKOrKana(_ scalar: UnicodeScalar) -> Bool {
        let v = scalar.value
        return (0x4E00...0x9FFF).contains(v) ||
               (0x3400...0x4DBF).contains(v) ||
               (0x3040...0x30FF).contains(v) ||
               (0xAC00...0xD7AF).contains(v)
    }
}
