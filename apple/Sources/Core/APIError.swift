import Foundation

public enum APIError: Error, Equatable, Sendable, LocalizedError {
    case invalidAddress
    case originMismatch
    case storageFailure
    case invalidCredentials(message: String)
    case totpRequired(message: String)
    case totpInvalid(message: String)
    case sessionExpired(reason: String, message: String)
    case reauthRequired(windowSeconds: Int, message: String)
    case credentialNotAllowed(message: String)
    case crossSiteRejected(message: String)
    case rateLimited(retryAfterSeconds: Int, message: String)
    case conflict(status: Int, code: String?, message: String)
    case networkFailure(message: String)
    case cancelled
    case serverError(status: Int, code: String?, message: String)

    /// Red-team C1 invariant: ONLY explicit terminal session expiry/revocation logs out and clears cache.
    /// `totp_required`, `totp_invalid`, `invalid_credentials`, `reauth_required`, and network errors NEVER log out.
    public var isTerminalSessionExpiry: Bool {
        if case .sessionExpired = self { return true }
        return false
    }

    public var isReauthRequired: Bool {
        if case .reauthRequired = self { return true }
        return false
    }

    public var isConflict: Bool {
        if case .conflict = self { return true }
        return false
    }

    public var errorDescription: String? {
        switch self {
        case .invalidAddress:
            return "请填写有效的 HTTPS 服务器地址。"
        case .originMismatch:
            return "请求目标与已登录服务器源不一致，已拦截发送令牌。"
        case .storageFailure:
            return "无法保存登录凭据，请解锁设备后重试。"
        case .invalidCredentials:
            return "用户名或密码不正确。"
        case .totpRequired:
            return "请输入两步验证动态码或恢复码。"
        case .totpInvalid:
            return "动态码或恢复码无效或已使用，请重试。"
        case .sessionExpired(_, let message):
            return message.isEmpty ? "登录已失效，请重新登录。" : message
        case .reauthRequired(_, let message):
            return message.isEmpty ? "此敏感操作需要先验证当前密码（10 分钟内有效）。" : message
        case .credentialNotAllowed(let message):
            return message.isEmpty ? "当前会话无权执行此操作。" : message
        case .crossSiteRejected:
            return "请求来源校验未通过，请重试。"
        case .rateLimited(let seconds, _):
            return "尝试次数过多，请等待 \(seconds) 秒后重试。"
        case .conflict(_, _, let message):
            return message.isEmpty ? "资源已在其他位置变更，请刷新后重试。" : message
        case .networkFailure(let message):
            return message.isEmpty ? "网络连接失败，请稍后重试。" : message
        case .cancelled:
            return "操作已取消。"
        case .serverError(let status, _, let message):
            if !message.isEmpty {
                return "\(message)（HTTP \(status)）"
            }
            return "服务器请求失败（HTTP \(status)）。"
        }
    }

    private static let terminalSessionCodes: Set<String> = [
        "session_expired",
        "session_invalid",
        "session_required",
        "native_session_invalid",
        "revoked"
    ]

    public static func fromHTTP(
        status: Int,
        data: Data,
        headers: [AnyHashable: Any] = [:],
        isAuthChallengeEndpoint: Bool = false
    ) -> APIError {
        let parsed = ParsedErrorPayload.decode(data)
        let code = parsed.code?.lowercased() ?? ""
        let message = parsed.message ?? ""

        switch status {
        case 401:
            if code == "totp_required" || (isAuthChallengeEndpoint && parsed.totpRequired == true && code != "totp_invalid") {
                return .totpRequired(message: message)
            }
            if code == "totp_invalid" {
                return .totpInvalid(message: message)
            }
            // P1-3 fix: Recognize explicit terminal session expiry/revocation codes BEFORE
            // `isAuthChallengeEndpoint` fallback so `/api/auth/reauth` returning `401 session_expired`
            // triggers session invalidation rather than a bogus "wrong password" error.
            if terminalSessionCodes.contains(code) {
                let reason = parsed.reason ?? (code == "revoked" ? "revoked" : "expired")
                return .sessionExpired(reason: reason, message: "登录已失效，请重新登录。")
            }
            if code == "invalid_credentials" || code == "invalid_password" || isAuthChallengeEndpoint {
                return .invalidCredentials(message: message)
            }
            let reason = parsed.reason ?? "expired"
            return .sessionExpired(reason: reason, message: "登录已失效，请重新登录。")

        case 403:
            if code == "reauth_required" {
                return .reauthRequired(
                    windowSeconds: parsed.reauthWindowSeconds ?? 600,
                    message: "此敏感操作需要先验证当前密码（10 分钟内有效）。"
                )
            }
            if code == "credential_not_allowed" {
                return .credentialNotAllowed(message: message)
            }
            if code == "cross_site_request" || code == "invalid_origin" || code == "invalid_csrf_token" {
                return .crossSiteRejected(message: message)
            }
            return .serverError(status: status, code: parsed.code, message: message)

        case 409, 412:
            return .conflict(status: status, code: parsed.code, message: message)

        case 429:
            let headerRetry = Self.parseRetryAfter(headers)
            let seconds = max(1, parsed.retryAfterSeconds ?? headerRetry ?? 30)
            return .rateLimited(retryAfterSeconds: seconds, message: message)

        default:
            return .serverError(status: status, code: parsed.code, message: message)
        }
    }

    private static func parseRetryAfter(_ headers: [AnyHashable: Any]) -> Int? {
        for (k, v) in headers {
            if String(describing: k).lowercased() == "retry-after",
               let raw = v as? String,
               let secs = Int(raw.trimmingCharacters(in: .whitespacesAndNewlines)),
               secs > 0 {
                return secs
            }
        }
        return nil
    }
}

private struct ParsedErrorPayload {
    let code: String?
    let message: String?
    let totpRequired: Bool?
    let reauthWindowSeconds: Int?
    let retryAfterSeconds: Int?
    let reason: String?

    static func decode(_ data: Data) -> ParsedErrorPayload {
        guard !data.isEmpty,
              let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            return ParsedErrorPayload(
                code: nil, message: nil, totpRequired: nil,
                reauthWindowSeconds: nil, retryAfterSeconds: nil, reason: nil
            )
        }
        let code = (json["code"] as? String) ?? (json["error"] as? String)
        let rawMsg = (json["detail"] as? String) ?? (json["message"] as? String) ?? (json["error"] as? String)
        let trimmedMsg: String? = rawMsg.flatMap { str in
            let t = str.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !t.isEmpty else { return nil }
            return t.count > 240 ? String(t.prefix(240)) + "…" : t
        }
        let details = json["details"] as? [String: Any]
        let totpReq = (json["totp_required"] as? Bool) ?? (details?["totp_required"] as? Bool)
        let reauthWin = details?["reauth_window_seconds"] as? Int
        let retryAfter = (json["retry_after_seconds"] as? Int) ?? (details?["retry_after_seconds"] as? Int)
        let reason = details?["reason"] as? String
        return ParsedErrorPayload(
            code: code?.trimmingCharacters(in: .whitespacesAndNewlines),
            message: trimmedMsg,
            totpRequired: totpReq,
            reauthWindowSeconds: reauthWin,
            retryAfterSeconds: retryAfter,
            reason: reason
        )
    }
}
