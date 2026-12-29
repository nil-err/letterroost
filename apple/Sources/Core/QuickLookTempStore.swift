import Foundation

/// Sandboxed temporary directory manager for QuickLook attachment previews.
/// - Writes files to `<temp>/lr-quicklook/<viewerSessionID>/<attachmentID>/<sanitizedName>` with `0600` permissions.
/// - Supports synchronous immediate cleanup on `.onDisappear`, message switch, logout, 401 expiry, and launch sweep.
public final class QuickLookTempStore: Sendable {
    public let rootURL: URL

    public init(temporaryDirectory: URL = FileManager.default.temporaryDirectory) {
        self.rootURL = temporaryDirectory.appendingPathComponent("lr-quicklook", isDirectory: true)
    }

    public static func sanitizeFilename(_ raw: String) -> String {
        let base = (raw as NSString).lastPathComponent
        let cleaned = base.unicodeScalars.map { scalar -> String in
            if CharacterSet.controlCharacters.contains(scalar) || scalar == "/" || scalar == "\\" || scalar == ":" {
                return "_"
            }
            return String(scalar)
        }.joined()
        let trimmed = cleaned.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.isEmpty || trimmed == "." || trimmed == ".." || trimmed.hasPrefix(".") {
            return "attachment.bin"
        }
        return trimmed
    }

    public func sessionDirectory(viewerSessionID: String) -> URL {
        let safeSession = Self.sanitizeFilename(viewerSessionID)
        return rootURL.appendingPathComponent(safeSession, isDirectory: true)
    }

    public func writeAttachment(
        viewerSessionID: String,
        attachmentID: String,
        filename: String,
        data: Data
    ) throws -> URL {
        let fm = FileManager.default
        let safeSession = Self.sanitizeFilename(viewerSessionID)
        let safeAttachment = Self.sanitizeFilename(attachmentID)
        let safeName = Self.sanitizeFilename(filename)

        let dir = rootURL
            .appendingPathComponent(safeSession, isDirectory: true)
            .appendingPathComponent(safeAttachment, isDirectory: true)
        try fm.createDirectory(at: dir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        try? fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: rootURL.path)

        let fileURL = dir.appendingPathComponent(safeName, isDirectory: false)
        try data.write(to: fileURL, options: [.atomic])
        try? fm.setAttributes([.posixPermissions: 0o600], ofItemAtPath: fileURL.path)
        var mutable = fileURL
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try? mutable.setResourceValues(values)
        return fileURL
    }

    /// Synchronously deletes a single viewer session directory (called on `.onDisappear` or message switch).
    public func cleanupViewerSession(_ viewerSessionID: String) {
        let fm = FileManager.default
        let dir = sessionDirectory(viewerSessionID: viewerSessionID)
        if fm.fileExists(atPath: dir.path) {
            try? fm.removeItem(at: dir)
        }
    }

    /// Synchronously sweeps the entire `lr-quicklook/` directory (called on logout, 401 expiry, and app launch).
    public func cleanupAll() {
        let fm = FileManager.default
        if fm.fileExists(atPath: rootURL.path) {
            try? fm.removeItem(at: rootURL)
        }
    }
}
