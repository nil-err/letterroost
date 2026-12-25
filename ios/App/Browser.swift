import SwiftUI
import WebKit
import UniformTypeIdentifiers

// Mail HTML renders inline at its full intrinsic content height (zero nested scrollbars,
// zero JavaScript, zero external network access).
struct MailHTML: UIViewRepresentable {
    let html: String
    @Binding var contentHeight: CGFloat

    final class Coordinator: NSObject, WKNavigationDelegate {
        var lastHTML = ""
        var observation: NSKeyValueObservation?
        var onHeightChange: ((CGFloat) -> Void)?

        func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction,
                     decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
            let initial = navigationAction.navigationType == .other &&
                navigationAction.request.url?.absoluteString == "about:blank"
            decisionHandler(initial ? .allow : .cancel)
        }

        func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
            reportHeight(webView.scrollView.contentSize.height)
        }

        func reportHeight(_ raw: CGFloat) {
            let clamped = max(120, ceil(raw))
            guard clamped.isFinite, clamped < 24000 else { return }
            DispatchQueue.main.async { [weak self] in
                self?.onHeightChange?(clamped)
            }
        }
    }

    func makeCoordinator() -> Coordinator { Coordinator() }

    private static func wrap(_ body: String) -> String {
        """
        <!doctype html><html><head><meta charset="utf-8">
        <meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'">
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
        coordinator.observation = view.scrollView.observe(\.contentSize, options: [.new]) { [weak coordinator] _, change in
            guard let size = change.newValue else { return }
            coordinator?.reportHeight(size.height)
        }
        coordinator.lastHTML = html
        view.loadHTMLString(Self.wrap(html), baseURL: nil)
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
            view.loadHTMLString(Self.wrap(html), baseURL: nil)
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
