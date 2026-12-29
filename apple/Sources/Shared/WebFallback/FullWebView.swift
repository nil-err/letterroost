import SwiftUI
import UniformTypeIdentifiers
import WebKit

public struct WebDownloadDocument: FileDocument {
    public static let readableContentTypes: [UTType] = [.data]
    public let data: Data
    public let name: String

    public init(data: Data, name: String) {
        self.data = data
        self.name = name
    }

    public init(configuration: ReadConfiguration) throws {
        guard let bytes = configuration.file.regularFileContents else {
            throw CocoaError(.fileReadUnknown)
        }
        self.init(data: bytes, name: configuration.file.preferredFilename ?? "附件")
    }

    public func fileWrapper(configuration: WriteConfiguration) throws -> FileWrapper {
        FileWrapper(regularFileWithContents: data)
    }
}

private enum PendingWebDialog: Identifiable {
    case confirm(id: UUID, title: String, message: String, onDecision: @MainActor (Bool) -> Void)
    case prompt(id: UUID, title: String, message: String, defaultText: String, onSubmit: @MainActor (String?) -> Void)
    case externalLink(id: UUID, host: String, url: URL)

    var id: UUID {
        switch self {
        case .confirm(let id, _, _, _),
             .prompt(let id, _, _, _, _),
             .externalLink(let id, _, _):
            return id
        }
    }
}

/// Pure SwiftUI full-web fallback controller (ZERO UIKit / UIAlertController dependency; works on iOS & macOS).
@MainActor
@Observable
private final class FullWebController: NSObject, WKNavigationDelegate, WKUIDelegate {
    let webView: WKWebView
    var site: SiteURL?
    var pendingDialog: PendingWebDialog?
    var promptText = ""
    var failure: String?
    var downloadDoc: WebDownloadDocument?
    var isExporting = false
    var isLoading = false

    private weak var session: SessionCoordinator?

    override init() {
        let configuration = WKWebViewConfiguration()
        configuration.websiteDataStore = .nonPersistent()
        self.webView = WKWebView(frame: .zero, configuration: configuration)
        super.init()
        self.webView.navigationDelegate = self
        self.webView.uiDelegate = self
        #if os(iOS)
        self.webView.allowsBackForwardNavigationGestures = true
        #endif
    }

    func load(session: SessionCoordinator) async {
        guard let record = session.session else { return }
        self.session = session
        self.site = record.site
        isLoading = true

        do {
            // Origin-confined content rule list: block cross-origin requests except cookie-less images.
            let pattern = "^" + NSRegularExpression.escapedPattern(for: record.site.base.absoluteString)
            let images: [String: Any] = ["url-filter": "^https?://", "resource-type": ["image"]]
            let rules: [[String: Any]] = [
                ["trigger": ["url-filter": "^https?://"], "action": ["type": "block"]],
                ["trigger": images, "action": ["type": "ignore-previous-rules"]],
                ["trigger": images, "action": ["type": "block-cookies"]],
                ["trigger": ["url-filter": pattern], "action": ["type": "ignore-previous-rules"]]
            ]
            let source = String(decoding: try JSONSerialization.data(withJSONObject: rules), as: UTF8.self)
            let identifier = UUID().uuidString
            if let rule = try await WKContentRuleListStore.default().compileContentRuleList(
                forIdentifier: identifier,
                encodedContentRuleList: source
            ) {
                webView.configuration.userContentController.add(rule)
                try? await WKContentRuleListStore.default().removeContentRuleList(forIdentifier: identifier)
            }
            guard !Task.isCancelled else { return }
            webView.load(URLRequest(url: record.site.base))
        } catch {
            isLoading = false
            failure = "完整网页版初始化失败，请稍后重试。"
        }
    }

    func stop() {
        resolvePendingDialogAsCancel()
        site = nil
        webView.stopLoading()
        webView.configuration.websiteDataStore.removeData(
            ofTypes: WKWebsiteDataStore.allWebsiteDataTypes(),
            modifiedSince: .distantPast,
            completionHandler: {}
        )
        downloadDoc = nil
    }

    func resolvePendingDialogAsCancel() {
        guard let dialog = pendingDialog else { return }
        pendingDialog = nil
        switch dialog {
        case .confirm(_, _, _, let onDecision):
            onDecision(false)
        case .prompt(_, _, _, _, let onSubmit):
            onSubmit(nil)
        case .externalLink:
            break
        }
    }

    func webView(_ webView: WKWebView, didStartProvisionalNavigation navigation: WKNavigation!) {
        isLoading = true
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        isLoading = false
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        isLoading = false
        let ns = error as NSError
        if ns.code != NSURLErrorCancelled && ns.domain != WKError.errorDomain {
            failure = "加载网页失败，请检查网络后刷新。"
        }
    }

    func webView(
        _ webView: WKWebView,
        decidePolicyFor action: WKNavigationAction,
        decisionHandler: @escaping @MainActor (WKNavigationActionPolicy) -> Void
    ) {
        guard let site, let url = action.request.url else {
            decisionHandler(.cancel)
            return
        }
        if action.targetFrame?.isMainFrame == false && ["about:blank", "about:srcdoc"].contains(url.absoluteString) {
            decisionHandler(.allow)
            return
        }
        guard site.contains(url) else {
            decisionHandler(.cancel)
            if action.navigationType == .linkActivated,
               action.targetFrame == nil,
               action.sourceFrame.isMainFrame,
               url.scheme?.lowercased() == "https",
               let host = url.host,
               url.user == nil, url.password == nil {
                resolvePendingDialogAsCancel()
                pendingDialog = .externalLink(id: UUID(), host: host, url: url)
            }
            return
        }
        if action.shouldPerformDownload {
            decisionHandler(.cancel)
            download(url)
        } else if action.targetFrame == nil {
            decisionHandler(.cancel)
            webView.load(action.request)
        } else {
            decisionHandler(.allow)
        }
    }

    func webView(
        _ webView: WKWebView,
        decidePolicyFor response: WKNavigationResponse,
        decisionHandler: @escaping @MainActor (WKNavigationResponsePolicy) -> Void
    ) {
        guard let site, let url = response.response.url else {
            decisionHandler(.cancel)
            return
        }
        if !response.isForMainFrame && ["about:blank", "about:srcdoc"].contains(url.absoluteString) {
            decisionHandler(.allow)
            return
        }
        guard site.contains(url) else {
            decisionHandler(.cancel)
            return
        }
        let header = (response.response as? HTTPURLResponse)?.value(forHTTPHeaderField: "Content-Disposition")
        if !response.canShowMIMEType || header?.lowercased().hasPrefix("attachment") == true {
            decisionHandler(.cancel)
            download(url)
        } else {
            decisionHandler(.allow)
        }
    }

    func webView(
        _ webView: WKWebView,
        runJavaScriptConfirmPanelWithMessage message: String,
        initiatedByFrame frame: WKFrameInfo,
        completionHandler: @escaping @MainActor (Bool) -> Void
    ) {
        guard frame.isMainFrame else {
            completionHandler(false)
            return
        }
        resolvePendingDialogAsCancel()
        pendingDialog = .confirm(
            id: UUID(),
            title: site?.base.host ?? "网页确认",
            message: message,
            onDecision: completionHandler
        )
    }

    func webView(
        _ webView: WKWebView,
        runJavaScriptTextInputPanelWithPrompt prompt: String,
        defaultText: String?,
        initiatedByFrame frame: WKFrameInfo,
        completionHandler: @escaping @MainActor (String?) -> Void
    ) {
        guard frame.isMainFrame else {
            completionHandler(nil)
            return
        }
        resolvePendingDialogAsCancel()
        promptText = defaultText ?? ""
        pendingDialog = .prompt(
            id: UUID(),
            title: site?.base.host ?? "网页输入",
            message: prompt,
            defaultText: defaultText ?? "",
            onSubmit: completionHandler
        )
    }

    private func download(_ url: URL) {
        guard let session, let site else { return }
        let basePrefix = site.base.path
        var relPath = url.path
        if basePrefix.count > 1 && relPath.hasPrefix(basePrefix) {
            relPath = "/" + String(relPath.dropFirst(basePrefix.count))
        }
        if let q = url.query, !q.isEmpty {
            relPath += "?\(q)"
        }
        guard relPath.hasPrefix("/api/") else {
            failure = "无法下载非 API 路径文件。"
            return
        }
        Task {
            do {
                let data = try await session.request(relPath)
                let name = QuickLookTempStore.sanitizeFilename(url.lastPathComponent)
                downloadDoc = WebDownloadDocument(data: data, name: name)
                isExporting = true
            } catch {
                failure = "无法下载附件，请稍后重试。"
            }
        }
    }
}

#if os(iOS)
private struct PlatformWebContainer: UIViewRepresentable {
    let webView: WKWebView
    func makeUIView(context: Context) -> WKWebView { webView }
    func updateUIView(_ uiView: WKWebView, context: Context) {}
}
#elseif os(macOS)
private struct PlatformWebContainer: NSViewRepresentable {
    let webView: WKWebView
    func makeNSView(context: Context) -> WKWebView { webView }
    func updateNSView(_ nsView: WKWebView, context: Context) {}
}
#endif

@MainActor
public struct FullWebView: View {
    let session: SessionCoordinator
    @Environment(\.dismiss) private var dismiss
    @Environment(\.openURL) private var openURL
    @State private var controller = FullWebController()

    public init(session: SessionCoordinator) {
        self.session = session
    }

    public var body: some View {
        NavigationStack {
            PlatformWebContainer(webView: controller.webView)
                .overlay(alignment: .top) {
                    TopProgressBar(isActive: controller.isLoading)
                }
                .navigationTitle("完整网页版")
                .lrInlineNavigationTitle()
                .toolbar {
                    ToolbarItem(placement: .cancellationAction) {
                        Button("返回") {
                            if controller.webView.canGoBack {
                                controller.webView.goBack()
                            } else {
                                dismiss()
                            }
                        }
                    }
                    ToolbarItemGroup(placement: .primaryAction) {
                        Button {
                            controller.webView.reload()
                        } label: {
                            Label("刷新", systemImage: "arrow.clockwise")
                        }
                        Button("关闭") { dismiss() }
                    }
                }
        }
        #if os(macOS)
        .frame(minWidth: 960, minHeight: 680)
        #endif
        .task {
            await controller.load(session: session)
        }
        .onChange(of: session.isAuthenticated) { _, authenticated in
            if !authenticated {
                controller.stop()
                dismiss()
            }
        }
        .onDisappear {
            controller.stop()
        }
        .fileExporter(
            isPresented: $controller.isExporting,
            document: controller.downloadDoc,
            contentType: .data,
            defaultFilename: controller.downloadDoc?.name
        ) { result in
            controller.downloadDoc = nil
            if case .failure = result {
                controller.failure = "附件保存失败。"
            }
        }
        .alert(
            dialogTitle,
            isPresented: Binding(
                get: { controller.pendingDialog != nil },
                set: { if !$0 { controller.resolvePendingDialogAsCancel() } }
            )
        ) {
            dialogActions
        } message: {
            Text(dialogMessage)
        }
        .alert(
            "网页版",
            isPresented: Binding(
                get: { controller.failure != nil },
                set: { if !$0 { controller.failure = nil } }
            )
        ) {
            Button("好", role: .cancel) {}
        } message: {
            Text(controller.failure ?? "")
        }
    }

    private var dialogTitle: String {
        switch controller.pendingDialog {
        case .confirm(_, let title, _, _), .prompt(_, let title, _, _, _):
            return title
        case .externalLink(_, let host, _):
            return "在系统浏览器打开 \(host)？"
        case nil:
            return ""
        }
    }

    private var dialogMessage: String {
        switch controller.pendingDialog {
        case .confirm(_, _, let message, _), .prompt(_, _, let message, _, _):
            return message
        case .externalLink(_, _, let url):
            return url.absoluteString
        case nil:
            return ""
        }
    }

    @ViewBuilder
    private var dialogActions: some View {
        switch controller.pendingDialog {
        case .confirm(_, _, _, let onDecision):
            Button("取消", role: .cancel) {
                controller.pendingDialog = nil
                onDecision(false)
            }
            Button("确定") {
                controller.pendingDialog = nil
                onDecision(true)
            }
        case .prompt(_, _, _, _, let onSubmit):
            TextField("请输入", text: $controller.promptText)
            Button("取消", role: .cancel) {
                controller.pendingDialog = nil
                onSubmit(nil)
            }
            Button("确定") {
                let text = controller.promptText
                controller.pendingDialog = nil
                onSubmit(text)
            }
        case .externalLink(_, _, let url):
            Button("取消", role: .cancel) {
                controller.pendingDialog = nil
            }
            Button("打开") {
                controller.pendingDialog = nil
                openURL(url)
            }
        case nil:
            EmptyView()
        }
    }
}
