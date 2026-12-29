import AppKit
import SwiftUI
import WebKit

/// Custom macOS `WKWebView` that forwards vertical scroll-wheel events to the enclosing SwiftUI `ScrollView`
/// whenever the email fits inline (<= 24,000pt), preventing mouse/trackpad scroll trapping.
@MainActor
private final class ForwardingScrollWKWebView: WKWebView {
    var allowsInternalVerticalScroll = false

    override func scrollWheel(with event: NSEvent) {
        let isPrimarilyVertical = abs(event.scrollingDeltaY) >= abs(event.scrollingDeltaX)
        if !allowsInternalVerticalScroll && isPrimarilyVertical {
            nextResponder?.scrollWheel(with: event)
            return
        }
        super.scrollWheel(with: event)
    }
}

/// macOS Light Reading Paper `WKWebView` bridge:
/// - Ephemeral `.nonPersistent()` data store & `allowsContentJavaScript = false`
/// - Custom `lr-inline://` `WKURLSchemeHandler` for zero-flash inline images
/// - `.defaultClient` JS height measurement up to `24,000pt` (debounced on inline image arrival)
/// - Supports `pageZoom` (`A-` / `100%` / `A+`) and horizontal scrolling for wide tables
@MainActor
public struct PlatformHTMLWebView: NSViewRepresentable {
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
        var lastZoom: CGFloat = 1.0
        var onLink: (@MainActor (URL) -> Void)?
        var onLayoutChange: (@MainActor (CGFloat, Bool) -> Void)?
        var schemeHandler: InlineImageSchemeHandler?
        var measureDebounceTask: Task<Void, Never>?
        fileprivate weak var webView: ForwardingScrollWKWebView?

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
            scheduleMeasure(delayMs: 25)
        }

        func scheduleMeasure(delayMs: UInt64 = 60) {
            measureDebounceTask?.cancel()
            measureDebounceTask = Task { @MainActor [weak self] in
                if delayMs > 0 {
                    try? await Task.sleep(for: .milliseconds(delayMs))
                }
                guard !Task.isCancelled, let self, let webView = self.webView else { return }
                let js = "Math.max(document.body ? document.body.scrollHeight : 0, document.documentElement ? document.documentElement.scrollHeight : 0)"
                guard let result = try? await webView.evaluateJavaScript(js, in: nil, contentWorld: .defaultClient),
                      let measured = result as? NSNumber else {
                    return
                }
                let scaled = CGFloat(measured.doubleValue) * max(0.5, webView.pageZoom)
                guard scaled.isFinite, scaled > 0 else { return }
                let overflows = scaled > HTMLTemplateBuilder.maxInlineHeight
                let targetHeight = overflows
                    ? HTMLTemplateBuilder.macOverflowViewportHeight
                    : max(120, ceil(scaled) + 8)
                webView.allowsInternalVerticalScroll = overflows
                self.onLayoutChange?(targetHeight, overflows)
            }
        }
    }

    public func makeCoordinator() -> Coordinator { Coordinator() }

    public func makeNSView(context: Context) -> WKWebView {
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
                    coordinator?.scheduleMeasure(delayMs: 60)
                }
            )
            coordinator.schemeHandler = handler
            config.setURLSchemeHandler(handler, forURLScheme: InlineImagePolicy.scheme)
        }

        let view = ForwardingScrollWKWebView(frame: .zero, configuration: config)
        view.navigationDelegate = coordinator
        view.allowsLinkPreview = false
        view.pageZoom = pageZoom
        coordinator.lastZoom = pageZoom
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

        let wrapped = HTMLTemplateBuilder.wrapLightReadingPaper(
            body: html,
            allowInlineScheme: allowInlineScheme,
            allowRemoteImages: allowRemoteImages
        )
        coordinator.lastRenderedKey = "\(allowRemoteImages)|\(html)"
        view.loadHTMLString(wrapped, baseURL: nil)
        return view
    }

    public func updateNSView(_ nsView: WKWebView, context: Context) {
        let coordinator = context.coordinator
        if abs(coordinator.lastZoom - pageZoom) >= 0.01 {
            coordinator.lastZoom = pageZoom
            nsView.pageZoom = pageZoom
            coordinator.scheduleMeasure(delayMs: 30)
        }
        let renderKey = "\(allowRemoteImages)|\(html)"
        if coordinator.lastRenderedKey != renderKey {
            coordinator.lastRenderedKey = renderKey
            let wrapped = HTMLTemplateBuilder.wrapLightReadingPaper(
                body: html,
                allowInlineScheme: allowInlineScheme,
                allowRemoteImages: allowRemoteImages
            )
            nsView.loadHTMLString(wrapped, baseURL: nil)
        }
    }

    public static func dismantleNSView(_ nsView: WKWebView, coordinator: Coordinator) {
        coordinator.measureDebounceTask?.cancel()
        coordinator.schemeHandler?.cancelAll()
        coordinator.onLayoutChange = nil
        coordinator.onLink = nil
        nsView.navigationDelegate = nil
    }
}
