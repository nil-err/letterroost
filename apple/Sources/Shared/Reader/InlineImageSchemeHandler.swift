import Foundation
import WebKit

/// Controlled `WKURLSchemeHandler` serving `lr-inline://message/<msgID>/attachment/<attID>` inline images
/// directly into `WKWebView` without any second-pass HTML reload flicker.
/// P1-7 fix: Atomically reserves count & byte budget BEFORE issuing network fetch, releases reservations
/// on stop/cancel/failure, and enforces strict actual-byte caps on commit.
@MainActor
public final class InlineImageSchemeHandler: NSObject, WKURLSchemeHandler {
    private struct ActiveFetch {
        let task: Task<Void, Never>
        let reservation: InlineImageReservation
    }

    private let session: SessionCoordinator?
    private let messageID: String
    private let attachments: [MailItem.Attachment]
    private let budget: InlineImageBudget
    private let onImageLoaded: (@MainActor () -> Void)?

    private var activeFetches: [ObjectIdentifier: ActiveFetch] = [:]
    private var stoppedTasks = Set<ObjectIdentifier>()

    public init(
        session: SessionCoordinator?,
        messageID: String,
        attachments: [MailItem.Attachment],
        budget: InlineImageBudget = InlineImageBudget(),
        onImageLoaded: (@MainActor () -> Void)? = nil
    ) {
        self.session = session
        self.messageID = messageID
        self.attachments = attachments
        self.budget = budget
        self.onImageLoaded = onImageLoaded
        super.init()
    }

    public func webView(_ webView: WKWebView, start urlSchemeTask: any WKURLSchemeTask) {
        let taskKey = ObjectIdentifier(urlSchemeTask as AnyObject)
        stoppedTasks.remove(taskKey)

        guard let url = urlSchemeTask.request.url,
              let resolution = InlineImagePolicy.validateRequest(
                  url: url,
                  expectedMessageID: messageID,
                  attachments: attachments
              ) else {
            failNotFound(urlSchemeTask, url: urlSchemeTask.request.url)
            return
        }

        if let cached = budget.cached(attachmentID: resolution.attachmentID) {
            deliver(data: cached.0, mimeType: cached.1, url: url, to: urlSchemeTask)
            return
        }

        guard let att = attachments.first(where: { $0.id == resolution.attachmentID }),
              let session,
              let capturedScope = session.currentScope,
              let reservation = budget.tryReserve(attachmentID: resolution.attachmentID, estimatedBytes: att.size) else {
            failNotFound(urlSchemeTask, url: url)
            return
        }

        let task = Task { @MainActor [weak self] in
            defer {
                if let self {
                    self.activeFetches.removeValue(forKey: taskKey)
                    self.budget.release(reservation)
                }
            }
            guard let self else { return }
            do {
                let data = try await session.request(resolution.apiPath, expectedScope: capturedScope)
                guard !Task.isCancelled, !self.stoppedTasks.contains(taskKey) else { return }
                guard self.budget.finalize(reservation, data: data, mimeType: resolution.mimeType) else {
                    self.failNotFound(urlSchemeTask, url: url)
                    return
                }
                self.deliver(data: data, mimeType: resolution.mimeType, url: url, to: urlSchemeTask)
                self.onImageLoaded?()
            } catch {
                guard !Task.isCancelled, !self.stoppedTasks.contains(taskKey) else { return }
                self.failNotFound(urlSchemeTask, url: url)
            }
        }
        activeFetches[taskKey] = ActiveFetch(task: task, reservation: reservation)
    }

    public func webView(_ webView: WKWebView, stop urlSchemeTask: any WKURLSchemeTask) {
        let taskKey = ObjectIdentifier(urlSchemeTask as AnyObject)
        stoppedTasks.insert(taskKey)
        if let active = activeFetches.removeValue(forKey: taskKey) {
            active.task.cancel()
            budget.release(active.reservation)
        }
    }

    public func cancelAll() {
        let items = activeFetches.values
        activeFetches.removeAll()
        for item in items {
            item.task.cancel()
            budget.release(item.reservation)
        }
    }

    private func deliver(data: Data, mimeType: String, url: URL, to task: any WKURLSchemeTask) {
        let response = URLResponse(
            url: url,
            mimeType: mimeType,
            expectedContentLength: data.count,
            textEncodingName: nil
        )
        task.didReceive(response)
        task.didReceive(data)
        task.didFinish()
    }

    private func failNotFound(_ task: any WKURLSchemeTask, url: URL?) {
        let response = HTTPURLResponse(
            url: url ?? URL(string: "lr-inline://not-found")!,
            statusCode: 404,
            httpVersion: "HTTP/1.1",
            headerFields: ["Content-Type": "application/octet-stream"]
        )!
        task.didReceive(response)
        task.didFinish()
    }
}
