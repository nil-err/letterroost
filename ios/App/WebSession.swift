import AuthenticationServices
import CryptoKit
import Foundation
import Security
import SwiftUI
import UIKit
import UniformTypeIdentifiers
import WebKit

enum WebError: LocalizedError {
    case address, login, storage, expired, response(Int, String?)

    var errorDescription: String? {
        switch self {
        case .address: return "请填写有效的 HTTPS 服务器地址。"
        case .login: return "网页登录未完成，请重试。"
        case .storage: return "无法保存登录信息，请解锁设备后重试。"
        case .expired: return "登录已失效，请重新登录。"
        case .response(let status, let detail):
            if let detail, !detail.isEmpty { return "\(detail)（HTTP \(status)）" }
            return "服务器请求失败（HTTP \(status)）。"
        }
    }
}

private struct Site: Codable {
    let base: URL
    let origin: String

    init(_ address: String) throws {
        var text = address.trimmingCharacters(in: .whitespacesAndNewlines)
        if !text.contains("://") { text = "https://" + text }
        guard var parts = URLComponents(string: text),
              parts.scheme?.lowercased() == "https", let host = parts.host, !host.isEmpty,
              parts.user == nil, parts.password == nil, parts.query == nil, parts.fragment == nil,
              (1...65535).contains(parts.port ?? 443), !text.contains("\\"),
              Self.safePath(parts.percentEncodedPath) else { throw WebError.address }
        parts.scheme = "https"
        parts.host = host.lowercased()
        if parts.port == 443 { parts.port = nil }
        if !parts.percentEncodedPath.hasSuffix("/") { parts.percentEncodedPath += "/" }
        guard let url = parts.url else { throw WebError.address }
        base = url
        parts.path = ""
        guard let authority = parts.url else { throw WebError.address }
        origin = authority.absoluteString
    }

    private static func safePath(_ path: String) -> Bool {
        path.split(separator: "/").allSatisfy { segment in
            guard let value = String(segment).removingPercentEncoding else { return false }
            return value != "." && value != ".." && !value.contains("/") && !value.contains("\\")
        }
    }

    func contains(_ url: URL) -> Bool {
        guard let parts = URLComponents(url: url, resolvingAgainstBaseURL: true),
              parts.scheme?.lowercased() == "https", parts.user == nil, parts.password == nil,
              url.host?.lowercased() == base.host?.lowercased(), (url.port ?? 443) == (base.port ?? 443),
              Self.safePath(parts.percentEncodedPath) else { return false }
        return parts.percentEncodedPath.hasPrefix(base.path(percentEncoded: true))
    }

    func api(_ path: String) throws -> URL {
        guard path.hasPrefix("/api/"), let relative = URLComponents(string: path),
              relative.fragment == nil, Self.safePath(relative.percentEncodedPath),
              let url = URL(string: String(path.dropFirst()), relativeTo: base)?.absoluteURL,
              contains(url) else { throw WebError.address }
        return url
    }
}

private struct LoginCookie: Codable {
    static let name = "mailhub_session"
    let site: Site
    let value: String
    let expires: Date

    init(site: Site, response: HTTPURLResponse) throws {
        guard let header = response.value(forHTTPHeaderField: "Set-Cookie"),
              let cookie = HTTPCookie.cookies(withResponseHeaderFields: ["Set-Cookie": header], for: site.base)
                .first(where: { $0.name == Self.name }),
              cookie.isHTTPOnly, cookie.isSecure, !cookie.value.isEmpty,
              cookie.domain.lowercased() == site.base.host?.lowercased() else { throw WebError.login }
        let expiration = cookie.expiresDate ?? Date().addingTimeInterval(3600)
        guard expiration > Date() else { throw WebError.login }
        self.site = site
        value = cookie.value
        expires = expiration
    }

    // Match the server's Path=/ so its logout Set-Cookie also removes this cookie.
    var webCookie: HTTPCookie? {
        let age = max(0, expires.timeIntervalSinceNow.rounded(.down))
        let header = "\(Self.name)=\(value); Path=/; Secure; HttpOnly; SameSite=Lax; Max-Age=\(String(format: "%.0f", age))"
        return HTTPCookie.cookies(withResponseHeaderFields: ["Set-Cookie": header], for: site.base).first
    }

    static func keychainService(bundleIdentifier: String?) -> String {
        guard let identifier = bundleIdentifier?.trimmingCharacters(in: .whitespacesAndNewlines),
              !identifier.isEmpty else { return "org.example.letterroost.ios.websession" }
        return identifier + ".websession"
    }

    private static var key: [String: Any] {
        [kSecClass as String: kSecClassGenericPassword,
         kSecAttrService as String: keychainService(bundleIdentifier: Bundle.main.bundleIdentifier),
         kSecAttrAccount as String: "active"]
    }

    static func restore() -> LoginCookie? {
        var query = key
        query[kSecReturnData as String] = true
        var result: CFTypeRef?
        guard SecItemCopyMatching(query as CFDictionary, &result) == errSecSuccess,
              let data = result as? Data, let saved = try? JSONDecoder().decode(Self.self, from: data),
              saved.expires > Date(), let site = try? Site(saved.site.base.absoluteString),
              site.base == saved.site.base, site.origin == saved.site.origin else { return nil }
        return saved
    }

    func save() throws {
        var item = Self.key
        item[kSecAttrAccessible as String] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        item[kSecValueData as String] = try JSONEncoder().encode(self)
        Self.clear()
        guard SecItemAdd(item as CFDictionary, nil) == errSecSuccess else { throw WebError.storage }
    }

    static func clear() {
        SecItemDelete(key as CFDictionary)
    }
}

private final class RejectRedirects: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

@MainActor
final class WebSession: NSObject, ObservableObject, ASWebAuthenticationPresentationContextProviding {
    @Published private(set) var connected = false
    fileprivate private(set) var login: LoginCookie?
    private var browser: ASWebAuthenticationSession?
    private var window: UIWindow?
    private var generation = UUID()
    private var expiration: Task<Void, Never>?
    private let network: URLSession

    override init() {
        let config = URLSessionConfiguration.ephemeral
        config.httpCookieStorage = nil
        config.httpShouldSetCookies = false
        config.urlCredentialStorage = nil
        config.urlCache = nil
        network = URLSession(configuration: config, delegate: RejectRedirects(), delegateQueue: nil)
        super.init()
        if let saved = LoginCookie.restore() { activate(saved) }
    }

    deinit { network.invalidateAndCancel() }

    private func activate(_ cookie: LoginCookie) {
        login = cookie
        expiration = Task { [weak self] in
            try? await Task.sleep(for: .seconds(max(0, cookie.expires.timeIntervalSinceNow)))
            if !Task.isCancelled { self?.invalidate() }
        }
        connected = true
    }

    fileprivate func invalidate() {
        generation = UUID()
        expiration?.cancel()
        browser?.cancel()
        login = nil
        LoginCookie.clear()
        connected = false
    }

    func presentationAnchor(for session: ASWebAuthenticationSession) -> ASPresentationAnchor {
        window ?? ASPresentationAnchor()
    }

    private func open(_ url: URL) async throws -> URL {
        guard let anchor = UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene })
            .first(where: { $0.activationState == .foregroundActive })?.keyWindow else { throw WebError.login }
        window = anchor
        defer { browser = nil; window = nil }
        return try await withCheckedThrowingContinuation { continuation in
            let auth = ASWebAuthenticationSession(url: url, callbackURLScheme: "letterroost-ios") { url, error in
                guard error == nil, let url else {
                    continuation.resume(throwing: WebError.login)
                    return
                }
                continuation.resume(returning: url)
            }
            auth.presentationContextProvider = self
            auth.prefersEphemeralWebBrowserSession = false
            browser = auth
            if !auth.start() { continuation.resume(throwing: WebError.login) }
        }
    }

    private func encode(_ bytes: Data) -> String {
        bytes.base64EncodedString().replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
    }

    private func randomString() throws -> String {
        var bytes = [UInt8](repeating: 0, count: 32)
        guard SecRandomCopyBytes(kSecRandomDefault, 32, &bytes) == errSecSuccess else { throw WebError.login }
        return encode(Data(bytes))
    }

    func connect(_ address: String) async throws {
        guard login == nil, browser == nil else { throw WebError.login }
        let site = try Site(address)
        let attempt = UUID()
        generation = attempt
        let state = try randomString()
        let verifier = try randomString()
        let challenge = encode(Data(SHA256.hash(data: Data(verifier.utf8))))
        let start = try site.api("/api/mobile/authorize").appending(queryItems: [
            URLQueryItem(name: "state", value: state), URLQueryItem(name: "code_challenge", value: challenge)
        ])
        let callback = try await open(start)
        try Task.checkCancellation()
        guard generation == attempt, callback.absoluteString.hasPrefix("letterroost-ios://oauth/callback?"),
              let parts = URLComponents(url: callback, resolvingAgainstBaseURL: false), parts.fragment == nil,
              let items = parts.queryItems, items.count == 2,
              items.first(where: { $0.name == "state" })?.value == state,
              let code = items.first(where: { $0.name == "code" })?.value, !code.isEmpty else { throw WebError.login }
        let body = try JSONEncoder().encode(["code": code, "code_verifier": verifier])
        let (data, response) = try await send(site, url: site.api("/api/mobile/exchange"), method: "POST", body: body)
        try Task.checkCancellation()
        guard generation == attempt, response.statusCode == 200,
              let result = try? JSONDecoder().decode([String: Bool].self, from: data),
              result["authenticated"] == true else { throw WebError.login }
        let cookie = try LoginCookie(site: site, response: response)
        try cookie.save()
        activate(cookie)
    }

    private func send(_ site: Site, url: URL, method: String, body: Data?,
                      contentType: String = "application/json", cookie: LoginCookie? = nil,
                      draftDigest: String? = nil) async throws -> (Data, HTTPURLResponse) {
        guard site.contains(url), cookie == nil || cookie?.site.base == site.base else { throw WebError.address }
        var request = URLRequest(url: url)
        request.httpMethod = method
        request.httpBody = body
        request.setValue(site.origin, forHTTPHeaderField: "Origin")
        if body != nil { request.setValue(contentType, forHTTPHeaderField: "Content-Type") }
        if let draftDigest { request.setValue("\"\(draftDigest)\"", forHTTPHeaderField: "If-Match") }
        if let cookie {
            request.setValue("\(LoginCookie.name)=\(cookie.value)", forHTTPHeaderField: "Cookie")
        }
        let (data, response) = try await network.data(for: request)
        guard let http = response as? HTTPURLResponse, http.url == url else { throw WebError.address }
        return (data, http)
    }

    func request(_ path: String, method: String = "GET", body: Data? = nil,
                 contentType: String = "application/json", draftDigest: String? = nil) async throws -> Data {
        guard let login else { throw WebError.expired }
        return try await fetch(login.site.api(path), method: method, body: body,
                               contentType: contentType, draftDigest: draftDigest).0
    }

    private static func parseServerError(_ data: Data) -> String? {
        guard !data.isEmpty,
              let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let raw = json["error"] as? String else { return nil }
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }
        if trimmed.count > 240 {
            return String(trimmed.prefix(240)) + "…"
        }
        return trimmed
    }

    fileprivate func fetch(_ url: URL, method: String = "GET", body: Data? = nil,
                           contentType: String = "application/json", draftDigest: String? = nil) async throws -> (Data, HTTPURLResponse) {
        guard let login, login.expires > Date() else { invalidate(); throw WebError.expired }
        let current = generation
        let (data, response) = try await send(login.site, url: url, method: method, body: body,
                                              contentType: contentType, cookie: login, draftDigest: draftDigest)
        guard generation == current else { throw CancellationError() }
        if response.statusCode == 401 { invalidate(); throw WebError.expired }
        guard (200..<300).contains(response.statusCode) else {
            throw WebError.response(response.statusCode, Self.parseServerError(data))
        }
        return (data, response)
    }

    func logout() async {
        let old = login
        invalidate()
        if let old, let url = try? old.site.api("/api/auth/logout") {
            _ = try? await send(old.site, url: url, method: "POST", body: Data("{}".utf8), cookie: old)
        }
    }
}

private struct WebAttachment: FileDocument {
    static var readableContentTypes: [UTType] { [.data] }
    let data: Data
    let name: String

    init(data: Data, name: String) {
        self.data = data
        self.name = name
    }

    init(configuration: ReadConfiguration) throws {
        guard let bytes = configuration.file.regularFileContents else { throw CocoaError(.fileReadUnknown) }
        self.init(data: bytes, name: configuration.file.preferredFilename ?? "附件")
    }

    func fileWrapper(configuration: WriteConfiguration) throws -> FileWrapper {
        FileWrapper(regularFileWithContents: data)
    }
}

@MainActor
private final class WebPage: NSObject, ObservableObject, WKNavigationDelegate, WKUIDelegate, WKHTTPCookieStoreObserver {
    let view: WKWebView
    private weak var session: WebSession?
    private var active: LoginCookie?
    private var store: WKHTTPCookieStore { view.configuration.websiteDataStore.httpCookieStore }
    @Published var attachment: WebAttachment?
    @Published var exporting = false
    @Published var failure: String?

    override init() {
        let configuration = WKWebViewConfiguration()
        configuration.websiteDataStore = .nonPersistent()
        view = WKWebView(frame: .zero, configuration: configuration)
        super.init()
        view.navigationDelegate = self
        view.uiDelegate = self
        view.allowsBackForwardNavigationGestures = true
    }

    func load(_ session: WebSession) async {
        guard let login = session.login, let cookie = login.webCookie else { return }
        self.session = session
        active = login
        do {
            // The email iframe CSP gates remote images per message. Strip cookies even
            // for other ports on the same host. Keep other external resources blocked.
            let pattern = "^" + NSRegularExpression.escapedPattern(for: login.site.base.absoluteString)
            let images: [String: Any] = ["url-filter": "^https?://", "resource-type": ["image"]]
            let rules: [[String: Any]] = [
                ["trigger": ["url-filter": "^https?://"], "action": ["type": "block"]],
                ["trigger": images, "action": ["type": "ignore-previous-rules"]],
                ["trigger": images, "action": ["type": "block-cookies"]],
                ["trigger": ["url-filter": pattern], "action": ["type": "ignore-previous-rules"]]
            ]
            let source = String(decoding: try JSONSerialization.data(withJSONObject: rules), as: UTF8.self)
            let identifier = UUID().uuidString
            let rule: WKContentRuleList? = try await WKContentRuleListStore.default().compileContentRuleList(
                forIdentifier: identifier, encodedContentRuleList: source)
            guard let rule else { throw WebError.login }
            view.configuration.userContentController.add(rule)
            try? await WKContentRuleListStore.default().removeContentRuleList(forIdentifier: identifier)
            guard !Task.isCancelled, isCurrent else { return }
            await store.setCookie(cookie)
            guard !Task.isCancelled, isCurrent else { return }
            store.add(self)
            view.load(URLRequest(url: login.site.base))
        } catch {
            failure = "网页版初始化失败，请重新打开。"
        }
    }

    private var isCurrent: Bool {
        guard let active, let login = session?.login else { return false }
        return active.site.base == login.site.base && active.value == login.value && active.expires > Date()
    }

    func stop() {
        guard active != nil else { return }
        active = nil
        store.remove(self)
        view.stopLoading()
        view.configuration.websiteDataStore.removeData(
            ofTypes: WKWebsiteDataStore.allWebsiteDataTypes(), modifiedSince: .distantPast, completionHandler: {})
        attachment = nil
    }

    func cookiesDidChange(in cookieStore: WKHTTPCookieStore) {
        Task { @MainActor in
            let cookies = await cookieStore.allCookies()
            guard isCurrent, let active else { return }
            if !cookies.contains(where: {
                $0.name == LoginCookie.name && $0.value == active.value &&
                $0.domain.lowercased() == active.site.base.host?.lowercased()
            }) {
                session?.invalidate()
            }
        }
    }

    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction,
                 decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        guard isCurrent, let url = action.request.url else { decisionHandler(.cancel); return }
        if action.targetFrame?.isMainFrame == false && ["about:blank", "about:srcdoc"].contains(url.absoluteString) {
            decisionHandler(.allow)
            return
        }
        guard active?.site.contains(url) == true else {
            decisionHandler(.cancel)
            // Account settings open provider OAuth links in a new tab. Never forward a
            // WKWebView request or its cookies, and never open an automatic redirect.
            if action.navigationType == .linkActivated, action.targetFrame == nil,
               action.sourceFrame.isMainFrame, url.scheme == "https", let host = url.host,
               url.user == nil, url.password == nil {
                dialog("在系统浏览器打开 \(host)？", frame: action.sourceFrame) { [weak self] answer in
                    guard answer != nil, self?.isCurrent == true else { return }
                    UIApplication.shared.open(url)
                }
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

    func webView(_ webView: WKWebView, decidePolicyFor response: WKNavigationResponse,
                 decisionHandler: @escaping (WKNavigationResponsePolicy) -> Void) {
        guard isCurrent, let url = response.response.url else { decisionHandler(.cancel); return }
        if !response.isForMainFrame && ["about:blank", "about:srcdoc"].contains(url.absoluteString) {
            decisionHandler(.allow)
            return
        }
        guard active?.site.contains(url) == true else { decisionHandler(.cancel); return }
        let header = (response.response as? HTTPURLResponse)?.value(forHTTPHeaderField: "Content-Disposition")
        if !response.canShowMIMEType || header?.lowercased().hasPrefix("attachment") == true {
            decisionHandler(.cancel)
            download(url)
        } else {
            decisionHandler(.allow)
        }
    }

    private func download(_ url: URL) {
        Task { @MainActor in
            guard isCurrent, let session else { return }
            do {
                let (data, response) = try await session.fetch(url)
                guard isCurrent else { return }
                attachment = WebAttachment(data: data, name: response.suggestedFilename ?? "附件")
                exporting = true
            } catch {
                failure = "无法下载附件，请稍后重试。"
            }
        }
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!,
                 withError error: Error) {
        if (error as NSError).code != NSURLErrorCancelled && (error as NSError).domain != WKError.errorDomain {
            failure = "加载网页失败，请检查网络后刷新。"
        }
    }

    private func dialog(_ message: String, frame: WKFrameInfo, input: String? = nil,
                        answer: @escaping (String?) -> Void) {
        guard isCurrent, frame.isMainFrame, let root = view.window?.rootViewController else {
            answer(nil)
            return
        }
        var presenter = root
        while let next = presenter.presentedViewController { presenter = next }
        let alert = UIAlertController(title: active?.site.base.host, message: message, preferredStyle: .alert)
        if let input { alert.addTextField { $0.text = input } }
        alert.addAction(UIAlertAction(title: "取消", style: .cancel) { _ in answer(nil) })
        alert.addAction(UIAlertAction(title: "确定", style: .default) { [weak alert] _ in
            answer(alert?.textFields?.first?.text ?? "")
        })
        presenter.present(alert, animated: true)
    }

    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping (Bool) -> Void) {
        dialog(message, frame: frame) { completionHandler($0 != nil) }
    }

    func webView(_ webView: WKWebView, runJavaScriptTextInputPanelWithPrompt prompt: String,
                 defaultText: String?, initiatedByFrame frame: WKFrameInfo,
                 completionHandler: @escaping (String?) -> Void) {
        dialog(prompt, frame: frame, input: defaultText ?? "", answer: completionHandler)
    }
}

private struct EmbeddedWebPage: UIViewRepresentable {
    let view: WKWebView
    func makeUIView(context: Context) -> WKWebView { view }
    func updateUIView(_ uiView: WKWebView, context: Context) {}
}

@MainActor
struct FullWebView: View {
    @ObservedObject var session: WebSession
    @Environment(\.dismiss) private var dismiss
    @StateObject private var page = WebPage()

    var body: some View {
        NavigationStack {
            EmbeddedWebPage(view: page.view)
                .navigationTitle("完整版网页")
                .navigationBarTitleDisplayMode(.inline)
                .toolbar {
                    ToolbarItem(placement: .topBarLeading) {
                        Button("返回") {
                            if page.view.canGoBack { page.view.goBack() } else { dismiss() }
                        }
                    }
                    ToolbarItemGroup(placement: .topBarTrailing) {
                        Button("刷新", systemImage: "arrow.clockwise") { page.view.reload() }
                        Button("关闭") { dismiss() }
                    }
                }
        }
        .task { await page.load(session) }
        .onChange(of: session.connected) { _, connected in
            if !connected { page.stop(); dismiss() }
        }
        .onDisappear { page.stop() }
        .fileExporter(isPresented: $page.exporting, document: page.attachment,
                      contentType: .data, defaultFilename: page.attachment?.name) { result in
            page.attachment = nil
            if case .failure = result { page.failure = "附件保存失败。" }
        }
        .alert("网页版", isPresented: Binding(get: { page.failure != nil },
                                            set: { if !$0 { page.failure = nil } })) {
            Button("好", role: .cancel) {}
        } message: {
            Text(page.failure ?? "")
        }
    }
}
