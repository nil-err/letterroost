import Foundation
import WebKit

/// Controlled `WKURLSchemeHandler` serving `lr-inline://message/<msgID>/attachment/<attID>` inline images
/// directly into `WKWebView` without any second-pass HTML reload flicker.
/// Enforces message ID match, attachment allowlist, safe MIME types, and 5 MiB / 8 MiB / 24-image budgets.
@MainActor
public final class InlineImageSchemeHandler: NSObject, WKURLSchemeHandler {
    private let session: SessionCoordinator?
    private let messageID: String
    private let attachments: [MailItem.Attachment]
    private let budget: InlineImageBudget
    private let onImageLoaded: (@MainActor () -> Void)?

    private var activeTasks: [ObjectIdentifier: Task<Void, Never>] = [:]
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
              budget.canReserveSlot(estimatedBytes: att.size),
              let session else {
            failNotFound(urlSchemeTask, url: url)
            return
        }

        let task = Task { @MainActor [weak self] in
            defer { self?.activeTasks.removeValue(forKey: taskKey) }
            guard let self else { return }
            do {
                let data = try await session.request(resolution.apiPath)
                guard !Task.isCancelled, !self.stoppedTasks.contains(taskKey) else { return }
                guard self.budget.commit(attachmentID: resolution.attachmentID, data: data, mimeType: resolution.mimeType) else {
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
        activeTasks[taskKey] = task
    }

    public func webView(_ webView: WKWebView, stop urlSchemeTask: any WKURLSchemeTask) {
        let taskKey = ObjectIdentifier(urlSchemeTask as AnyObject)
        stoppedTasks.insert(taskKey)
        activeTasks.removeValue(forKey: taskKey)?.cancel()
    }

    public func cancelAll() {
        for (_, task) in activeTasks {
            task.cancel()
        }
        activeTasks.removeAll()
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
