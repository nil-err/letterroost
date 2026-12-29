import Foundation

public protocol HTTPTransport: Sendable {
    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse)
}

private final class RejectRedirectsDelegate: NSObject, URLSessionTaskDelegate, Sendable {
    func urlSession(
        _ session: URLSession,
        task: URLSessionTask,
        willPerformHTTPRedirection response: HTTPURLResponse,
        newRequest request: URLRequest,
        completionHandler: @escaping (URLRequest?) -> Void
    ) {
        completionHandler(nil)
    }
}

/// Ephemeral HTTP transport with zero cookie storage, zero credential storage, zero URLCache, and redirect rejection.
public final class EphemeralHTTPTransport: HTTPTransport, @unchecked Sendable {
    private let session: URLSession
    private let delegate: RejectRedirectsDelegate

    public init(timeoutInterval: TimeInterval = 30) {
        let config = URLSessionConfiguration.ephemeral
        config.httpCookieStorage = nil
        config.httpShouldSetCookies = false
        config.urlCredentialStorage = nil
        config.urlCache = nil
        config.timeoutIntervalForRequest = timeoutInterval
        config.timeoutIntervalForResource = 120
        let delegate = RejectRedirectsDelegate()
        self.delegate = delegate
        self.session = URLSession(configuration: config, delegate: delegate, delegateQueue: nil)
    }

    deinit {
        session.invalidateAndCancel()
    }

    public func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        do {
            let (data, response) = try await session.data(for: request)
            guard let http = response as? HTTPURLResponse else {
                throw APIError.networkFailure(message: "服务器响应格式异常。")
            }
            guard http.url == request.url else {
                throw APIError.originMismatch
            }
            return (data, http)
        } catch let apiError as APIError {
            throw apiError
        } catch is CancellationError {
            throw APIError.cancelled
        } catch let urlError as URLError where urlError.code == .cancelled {
            throw APIError.cancelled
        } catch {
            throw APIError.networkFailure(message: error.localizedDescription)
        }
    }
}
