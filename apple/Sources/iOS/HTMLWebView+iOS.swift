import SwiftUI
import UIKit
import WebKit

/// iOS Light Reading Paper `WKWebView` bridge:
/// - Ephemeral `.nonPersistent()` data store & `allowsContentJavaScript = false`
/// - Custom `lr-inline://` `WKURLSchemeHandler` for zero-flash inline images
/// - `.defaultClient` JS height measurement up to `24,000pt` (+ KVO fallback)
/// - Supports wide-table horizontal scroll and pinch zoom (`1.0...3.0`)
@MainActor
public struct PlatformHTMLWebView: UIViewRepresentable {
    let html: String
    let messageID: String
    let attachments: [MailItem.Attachment]
    let session: SessionCoordinator?
    let allowInlineScheme: Bool
    let allowRemoteImages: Bool
    let pageZoom: CGFloat
    @Binding var contentHeight: CGFloat
    @Binding var isOverflowing: Bool
    @Binding var externalLink: URL?

    public init(
        html: String,
        messageID: String,
        attachments: [MailItem.Attachment],
        session: SessionCoordinator?,
        allowInlineScheme: Bool = true,
        allowRemoteImages: Bool = false,
        pageZoom: CGFloat = 1.0,
        contentHeight: Binding<CGFloat>,
        isOverflowing: Binding<Bool>,
        externalLink: Binding<URL?>
    ) {
        self.html = html
        self.messageID = messageID
        self.attachments = attachments
        self.session = session
        self.allowInlineScheme = allowInlineScheme
        self.allowRemoteImages = allowRemoteImages
        self.pageZoom = pageZoom
        self._contentHeight = contentHeight
        self._isOverflowing = isOverflowing
        self._externalLink = externalLink
    }

    @MainActor
    public final class Coordinator: NSObject, WKNavigationDelegate {
        var lastRenderedKey = ""
        var onLink: (@MainActor (URL) -> Void)?
        var onLayoutChange: (@MainActor (CGFloat, Bool) -> Void)?
        var schemeHandler: InlineImageSchemeHandler?
        var observation: NSKeyValueObservation?
        var measureDebounceTask: Task<Void, Never>?
        weak var webView: WKWebView?

        public func webView(
            _ webView: WKWebView,
            decidePolicyFor navigationAction: WKNavigationAction,
            decisionHandler: @escaping @MainActor (WKNavigationActionPolicy) -> Void
        ) {
            let initial = navigationAction.navigationType == .other &&
                navigationAction.request.url?.absoluteString == "about:blank"
            decisionHandler(initial ? .allow : .cancel)

            guard navigationAction.navigationType == .linkActivated,
                  let url = navigationAction.request.url,
                  let scheme = url.scheme?.lowercased(),
                  url.user == nil, url.password == nil,
                  scheme == "mailto" || (["http", "https"].contains(scheme) && url.host?.isEmpty == false) else {
                return
            }
            onLink?(url)
        }

        public func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
            scheduleMeasure(for: webView, delayMs: 20)
        }

        func scheduleMeasure(for webView: WKWebView, delayMs: UInt64 = 60) {
            measureDebounceTask?.cancel()
            measureDebounceTask = Task { @MainActor [weak self, weak webView] in
                if delayMs > 0 {
                    try? await Task.sleep(for: .milliseconds(delayMs))
                }
                guard !Task.isCancelled, let self, let webView else { return }
                let js = "Math.max(document.body ? document.body.scrollHeight : 0, document.documentElement ? document.documentElement.scrollHeight : 0)"
                if let result = try? await webView.evaluateJavaScript(js, in: nil, contentWorld: .defaultClient),
                   let measured = result as? NSNumber {
                    self.applyLayoutHeight(for: webView, rawHeight: CGFloat(measured.doubleValue))
                } else {
                    self.applyLayoutHeight(for: webView, rawHeight: webView.scrollView.contentSize.height)
                }
            }
        }

        func applyLayoutHeight(for webView: WKWebView, rawHeight: CGFloat) {
            guard rawHeight.isFinite, rawHeight > 0 else { return }
            let overflows = rawHeight > HTMLTemplateBuilder.maxInlineHeight
            let targetHeight = overflows
                ? HTMLTemplateBuilder.iosOverflowViewportHeight
                : max(120, ceil(rawHeight))
            let wideContent = webView.scrollView.contentSize.width > webView.bounds.width + 4
            let shouldEnableScroll = overflows || wideContent || webView.scrollView.zoomScale > 1.01
            if webView.scrollView.isScrollEnabled != shouldEnableScroll {
                webView.scrollView.isScrollEnabled = shouldEnableScroll
                webView.scrollView.bounces = overflows
            }
            onLayoutChange?(targetHeight, overflows)
        }
    }

    public func makeCoordinator() -> Coordinator { Coordinator() }

    public func makeUIView(context: Context) -> WKWebView {
        let config = WKWebViewConfiguration()
        config.websiteDataStore = .nonPersistent()
        config.defaultWebpagePreferences.allowsContentJavaScript = false

        let coordinator = context.coordinator
        if allowInlineScheme {
            let handler = InlineImageSchemeHandler(
                session: session,
                messageID: messageID,
                attachments: attachments,
                onImageLoaded: { [weak coordinator] in
                    if let webView = coordinator?.webView {
                        coordinator?.scheduleMeasure(for: webView, delayMs: 60)
                    }
                }
            )
            coordinator.schemeHandler = handler
            config.setURLSchemeHandler(handler, forURLScheme: InlineImagePolicy.scheme)
        }

        let view = WKWebView(frame: .zero, configuration: config)
        view.navigationDelegate = coordinator
        view.allowsLinkPreview = false
        view.isOpaque = true
        view.backgroundColor = UIColor.white
        view.scrollView.backgroundColor = UIColor.white
        view.scrollView.isScrollEnabled = false
        view.scrollView.bounces = false
        view.scrollView.minimumZoomScale = 1.0
        view.scrollView.maximumZoomScale = 3.0
        coordinator.webView = view

        let heightBinding = _contentHeight
        let overflowBinding = _isOverflowing
        coordinator.onLayoutChange = { nextHeight, overflowing in
            if abs(heightBinding.wrappedValue - nextHeight) >= 2 {
                heightBinding.wrappedValue = nextHeight
            }
            if overflowBinding.wrappedValue != overflowing {
                overflowBinding.wrappedValue = overflowing
            }
        }
        let linkBinding = _externalLink
        coordinator.onLink = { url in
            linkBinding.wrappedValue = url
        }

        coordinator.observation = view.scrollView.observe(\.contentSize, options: [.new]) { [weak coordinator, weak view] _, change in
            guard let size = change.newValue else { return }
            Task { @MainActor in
                guard let coordinator, let view else { return }
                coordinator.applyLayoutHeight(for: view, rawHeight: size.height)
            }
        }

        let wrapped = HTMLTemplateBuilder.wrapLightReadingPaper(
            body: html,
            allowInlineScheme: allowInlineScheme,
            allowRemoteImages: allowRemoteImages
        )
        coordinator.lastRenderedKey = "\(allowRemoteImages)|\(html)"
        view.loadHTMLString(wrapped, baseURL: nil)
        return view
    }

    public func updateUIView(_ view: WKWebView, context: Context) {
        let coordinator = context.coordinator
        let renderKey = "\(allowRemoteImages)|\(html)"
        if coordinator.lastRenderedKey != renderKey {
            coordinator.lastRenderedKey = renderKey
            view.scrollView.isScrollEnabled = false
            view.scrollView.bounces = false
            let wrapped = HTMLTemplateBuilder.wrapLightReadingPaper(
                body: html,
                allowInlineScheme: allowInlineScheme,
                allowRemoteImages: allowRemoteImages
            )
            view.loadHTMLString(wrapped, baseURL: nil)
        }
    }

    public static func dismantleUIView(_ uiView: WKWebView, coordinator: Coordinator) {
        coordinator.measureDebounceTask?.cancel()
        coordinator.schemeHandler?.cancelAll()
        coordinator.observation?.invalidate()
        coordinator.observation = nil
        coordinator.onLayoutChange = nil
        coordinator.onLink = nil
        uiView.navigationDelegate = nil
    }
}
