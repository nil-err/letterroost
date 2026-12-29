import SwiftUI
import WebKit
import UniformTypeIdentifiers

// Mail HTML renders inline at its intrinsic height up to maxInlineHeight with no nested scrollbars;
// for exceptionally long emails (> maxInlineHeight), frame height is capped to a comfortable
// scrollable viewport and internal scrolling is re-enabled so the full tail stays reachable.
struct MailHTML: UIViewRepresentable {
    static let maxInlineHeight: CGFloat = 6000
    static let overflowViewportHeight: CGFloat = 680

    let html: String
    let allowRemoteImages: Bool
    @Binding var contentHeight: CGFloat
    @Binding var externalLink: URL?

    final class Coordinator: NSObject, WKNavigationDelegate {
        var lastHTML = ""
        var onLink: ((URL) -> Void)?
        var observation: NSKeyValueObservation?
        var onHeightChange: ((CGFloat) -> Void)?

        func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction,
                     decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
            let initial = navigationAction.navigationType == .other &&
                navigationAction.request.url?.absoluteString == "about:blank"
            decisionHandler(initial ? .allow : .cancel)
            guard navigationAction.navigationType == .linkActivated,
                  let url = navigationAction.request.url, let scheme = url.scheme?.lowercased(),
                  url.user == nil, url.password == nil,
                  scheme == "mailto" || (["http", "https"].contains(scheme) && url.host?.isEmpty == false)
            else { return }
            onLink?(url)
        }

        func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
            applyLayoutHeight(for: webView, rawHeight: webView.scrollView.contentSize.height)
        }

        func applyLayoutHeight(for webView: WKWebView, rawHeight: CGFloat) {
            guard rawHeight.isFinite, rawHeight > 0 else { return }
            let needsInternalScroll = rawHeight > MailHTML.maxInlineHeight
            let targetHeight = needsInternalScroll
                ? MailHTML.overflowViewportHeight
                : max(120, ceil(rawHeight))
            DispatchQueue.main.async { [weak self, weak webView] in
                if let webView {
                    if webView.scrollView.isScrollEnabled != needsInternalScroll {
                        webView.scrollView.isScrollEnabled = needsInternalScroll
                        webView.scrollView.bounces = needsInternalScroll
                    }
                }
                self?.onHeightChange?(targetHeight)
            }
        }
    }

    func makeCoordinator() -> Coordinator { Coordinator() }

    private func wrap(_ body: String) -> String {
        """
        <!doctype html><html><head><meta charset="utf-8">
        <meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src data:\(allowRemoteImages ? " https: http:" : ""); style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'">
        <meta name="viewport" content="width=device-width, initial-scale=1">
        <style>
          html, body {
            margin: 0;
            padding: 4px 0 12px 0;
            font: -apple-system-body;
            color: #101828;
            background: transparent;
            overflow-wrap: anywhere;
            word-wrap: break-word;
            line-height: 1.6;
          }
          @media (prefers-color-scheme: dark) {
            html, body { color: #f2f4f7; }
            a { color: #93c5fd; }
          }
          img { max-width: 100%; height: auto; }
          pre { white-space: pre-wrap; }
          table { max-width: 100%; border-collapse: collapse; }
          a { color: #1d4ed8; }
        </style>
        </head><body>\(body)</body></html>
        """
    }

    func makeUIView(context: Context) -> WKWebView {
        let config = WKWebViewConfiguration()
        config.websiteDataStore = .nonPersistent()
        config.defaultWebpagePreferences.allowsContentJavaScript = false
        let view = WKWebView(frame: .zero, configuration: config)
        view.navigationDelegate = context.coordinator
        view.allowsLinkPreview = false
        view.isOpaque = false
        view.backgroundColor = .clear
        view.scrollView.isScrollEnabled = false
        view.scrollView.bounces = false
        view.scrollView.backgroundColor = .clear

        let coordinator = context.coordinator
        let heightBinding = _contentHeight
        coordinator.onHeightChange = { nextHeight in
            if abs(heightBinding.wrappedValue - nextHeight) >= 2 {
                heightBinding.wrappedValue = nextHeight
            }
        }
        coordinator.observation = view.scrollView.observe(\.contentSize, options: [.new]) { [weak coordinator, weak view] _, change in
            guard let size = change.newValue, let view else { return }
            coordinator?.applyLayoutHeight(for: view, rawHeight: size.height)
        }
        let linkBinding = _externalLink
        coordinator.onLink = { linkBinding.wrappedValue = $0 }
        coordinator.lastHTML = html
        view.loadHTMLString(wrap(html), baseURL: nil)
        return view
    }

    func updateUIView(_ view: WKWebView, context: Context) {
        let coordinator = context.coordinator
        let heightBinding = _contentHeight
        coordinator.onHeightChange = { nextHeight in
            if abs(heightBinding.wrappedValue - nextHeight) >= 2 {
                heightBinding.wrappedValue = nextHeight
            }
        }
        if coordinator.lastHTML != html {
            coordinator.lastHTML = html
            view.scrollView.isScrollEnabled = false
            view.scrollView.bounces = false
            view.loadHTMLString(wrap(html), baseURL: nil)
        }
    }

    static func dismantleUIView(_ uiView: WKWebView, coordinator: Coordinator) {
        coordinator.observation?.invalidate()
        coordinator.observation = nil
        coordinator.onHeightChange = nil
        uiView.navigationDelegate = nil
    }
}

struct MailDownload: FileDocument {
    static var readableContentTypes: [UTType] { [.data] }
    let data: Data
    init(data: Data) { self.data = data }
    init(configuration: ReadConfiguration) throws {
        guard let bytes = configuration.file.regularFileContents else { throw CocoaError(.fileReadCorruptFile) }
        data = bytes
    }
    func fileWrapper(configuration: WriteConfiguration) throws -> FileWrapper {
        FileWrapper(regularFileWithContents: data)
    }
}
