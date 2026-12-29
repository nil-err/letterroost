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

/// P1-6 fix: Generation-guarded QuickLook download & lifecycle controller.
/// On leave / message switch, immediately increments generation, rotates `viewerSessionID`,
/// cancels every in-flight download task, deletes the previous directory, and re-checks generation
/// before AND after writing temp files so late responses can NEVER recreate cleaned directories.
@MainActor
@Observable
public final class QuickLookSessionController {
    public let store: QuickLookTempStore
    public private(set) var generation: UInt64 = 1
    public private(set) var viewerSessionID: String = UUID().uuidString
    public private(set) var downloadingIDs = Set<String>()
    public private(set) var downloadedURLs: [String: URL] = [:]
    public var previewURL: URL?

    private var inFlightTasks: [String: Task<Void, Never>] = [:]

    public init(store: QuickLookTempStore) {
        self.store = store
    }

    public func openOrDownload(
        attachmentID: String,
        filename: String,
        fetcher: @escaping @Sendable () async throws -> Data,
        onError: @escaping @MainActor (String) -> Void
    ) {
        if let existing = downloadedURLs[attachmentID], FileManager.default.fileExists(atPath: existing.path) {
            previewURL = existing
            return
        }
        guard downloadingIDs.insert(attachmentID).inserted else { return }

        let capturedGen = generation
        let capturedSessionID = viewerSessionID

        let task = Task { @MainActor [weak self] in
            defer {
                if let self, self.generation == capturedGen {
                    self.downloadingIDs.remove(attachmentID)
                    self.inFlightTasks.removeValue(forKey: attachmentID)
                }
            }
            do {
                let data = try await fetcher()
                guard !Task.isCancelled,
                      let self,
                      self.generation == capturedGen,
                      self.viewerSessionID == capturedSessionID else {
                    return
                }
                let localURL = try self.store.writeAttachment(
                    viewerSessionID: capturedSessionID,
                    attachmentID: attachmentID,
                    filename: filename.isEmpty ? "attachment.bin" : filename,
                    data: data
                )
                // Re-check generation after disk write in case cleanup interleaved.
                guard !Task.isCancelled,
                      self.generation == capturedGen,
                      self.viewerSessionID == capturedSessionID else {
                    self.store.cleanupViewerSession(capturedSessionID)
                    return
                }
                self.downloadedURLs[attachmentID] = localURL
                self.previewURL = localURL
            } catch let apiError as APIError where apiError == .cancelled {
                return
            } catch is CancellationError {
                return
            } catch {
                guard let self, self.generation == capturedGen else { return }
                onError("无法预览附件：\(error.localizedDescription)")
            }
        }
        inFlightTasks[attachmentID] = task
    }

    /// Cancels all in-flight downloads, advances generation, rotates `viewerSessionID`, and deletes the old temp directory.
    public func invalidateAndCleanup() {
        generation &+= 1
        let tasks = inFlightTasks.values
        inFlightTasks.removeAll()
        for task in tasks {
            task.cancel()
        }
        let oldSessionID = viewerSessionID
        viewerSessionID = UUID().uuidString
        previewURL = nil
        downloadedURLs.removeAll()
        downloadingIDs.removeAll()
        store.cleanupViewerSession(oldSessionID)
    }
}
