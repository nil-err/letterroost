import Foundation

public struct PendingReauthRequest: Identifiable, Sendable {
    public let id = UUID()
    public let reason: String
    public let windowSeconds: Int
}

/// Central authentication, token lifecycle, 401 semantic separation, and Red-Team C1 `(origin, subjectId, sessionGen)` coordinator.
@MainActor
@Observable
public final class SessionCoordinator {
    public private(set) var session: NativeSessionRecord?
    public private(set) var sessionGen: UInt64 = 0
    public private(set) var sessionExpiredNotice: String?
    public private(set) var pendingReauth: PendingReauthRequest?
    public private(set) var isRefreshingToken = false

    public let transport: HTTPTransport
    public let keychain: SessionKeychainStoring
    public let cacheStore: MailCacheStore
    public let contactIndex: LocalContactIndex
    public let quickLookStore: QuickLookTempStore
    public let preferences: AppPreferences
    public let clock: @Sendable () -> Date

    /// Optional hook invoked after a terminal session invalidation or logout so stores can reset in-memory state.
    public var onSessionReset: (@MainActor () -> Void)?

    /// Optional test/UI hook overriding the interactive ReauthSheet prompt.
    public var customReauthPrompter: (@MainActor (Int) async -> Bool)?

    private var activeTaskCancels: [UUID: @Sendable () -> Void] = [:]
    private var reauthContinuation: CheckedContinuation<Bool, Never>?
    private var expirationTask: Task<Void, Never>?

    public var isAuthenticated: Bool { session != nil }

    public var currentScope: SessionScope? {
        guard let session else { return nil }
        return SessionScope(
            origin: session.site.origin,
            subjectId: session.subjectId,
            sessionId: session.sessionId,
            sessionGen: sessionGen
        )
    }

    public init(
        transport: HTTPTransport = EphemeralHTTPTransport(),
        keychain: SessionKeychainStoring = KeychainSessionStore(),
        cacheStore: MailCacheStore = MailCacheStore(),
        contactIndex: LocalContactIndex = LocalContactIndex(),
        quickLookStore: QuickLookTempStore = QuickLookTempStore(),
        preferences: AppPreferences? = nil,
        clock: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.transport = transport
        self.keychain = keychain
        self.cacheStore = cacheStore
        self.contactIndex = contactIndex
        self.quickLookStore = quickLookStore
        self.preferences = preferences ?? AppPreferences()
        self.clock = clock

        // Sweep any leftover QuickLook temp files from prior runs.
        quickLookStore.cleanupAll()

        if let restored = keychain.load(now: clock()) {
            self.sessionGen = 1
            self.session = restored
            scheduleLocalExpirationCheck(for: restored, gen: 1)
        }
    }

    // MARK: - Scope Verification (Red-Team C1)

    public func isCurrentScope(_ scope: SessionScope) -> Bool {
        guard let session else { return false }
        return scope.sessionGen == sessionGen &&
               scope.origin == session.site.origin &&
               scope.subjectId == session.subjectId &&
               scope.sessionId == session.sessionId
    }

    // MARK: - Native Direct Login (`lr_app_`)

    public static func defaultDeviceLabel() -> String {
        #if os(macOS)
        let host = ProcessInfo.processInfo.hostName
            .replacingOccurrences(of: ".local", with: "")
            .trimmingCharacters(in: .whitespacesAndNewlines)
        let candidate = host.isEmpty ? "LetterRoost macOS" : "\(host) (macOS)"
        #else
        let candidate = "LetterRoost iOS"
        #endif
        return sanitizeDeviceLabel(candidate)
    }

    public static func defaultPlatform() -> String {
        #if os(macOS)
        return "macos"
        #else
        return "ios"
        #endif
    }

    public static func sanitizeDeviceLabel(_ raw: String) -> String {
        let filtered = raw.unicodeScalars
            .filter { !CharacterSet.controlCharacters.contains($0) }
            .map(String.init)
            .joined()
            .trimmingCharacters(in: .whitespacesAndNewlines)
        if filtered.isEmpty { return "Apple App" }
        var bytes = 0
        var out = ""
        for ch in filtered {
            let len = String(ch).utf8.count
            if bytes + len > 120 { break }
            out.append(ch)
            bytes += len
        }
        return out.isEmpty ? "Apple App" : out
    }

    /// Native direct login against `POST /api/mobile/auth/login`.
    /// - `401 totp_required` / `totp_invalid` / `invalid_credentials` NEVER clear existing session state.
    @discardableResult
    public func login(
        address: String,
        username: String,
        password: String,
        totpCode: String = "",
        recoveryCode: String = "",
        platform: String = SessionCoordinator.defaultPlatform(),
        deviceLabel: String = SessionCoordinator.defaultDeviceLabel()
    ) async throws -> NativeSessionRecord {
        let site = try SiteURL(address)
        let url = try site.api("/api/mobile/auth/login")

        var payload: [String: String] = [
            "username": username.trimmingCharacters(in: .whitespacesAndNewlines),
            "password": password,
            "platform": platform,
            "device_label": Self.sanitizeDeviceLabel(deviceLabel)
        ]
        let cleanTOTP = totpCode.trimmingCharacters(in: .whitespacesAndNewlines)
        let cleanRecovery = recoveryCode.trimmingCharacters(in: .whitespacesAndNewlines)
        if !cleanTOTP.isEmpty {
            payload["totp_code"] = cleanTOTP
        }
        if !cleanRecovery.isEmpty {
            payload["recovery_code"] = cleanRecovery
        }

        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.setValue("application/json, application/problem+json;q=0.9", forHTTPHeaderField: "Accept")
        req.setValue(site.origin, forHTTPHeaderField: "Origin")
        req.httpBody = try JSONEncoder().encode(payload)

        let (data, response) = try await transport.send(req)
        guard (200..<300).contains(response.statusCode) else {
            throw APIError.fromHTTP(
                status: response.statusCode,
                data: data,
                headers: response.allHeaderFields,
                isAuthChallengeEndpoint: true
            )
        }

        let decoder = Self.makeDecoder()
        let profile = try decoder.decode(NativeAuthProfileDTO.self, from: data)
        guard let token = profile.token, token.hasPrefix("lr_app_") else {
            throw APIError.serverError(status: response.statusCode, code: "invalid_token", message: "服务端未签发有效的原生会话令牌。")
        }

        let now = clock()
        let expiresAt = RFC3339Date.parse(profile.expiresAt) ?? now.addingTimeInterval(30 * 86_400)
        let absoluteExpiresAt = RFC3339Date.parse(profile.absoluteExpiresAt) ?? now.addingTimeInterval(90 * 86_400)
        let clampedExpires = min(expiresAt, absoluteExpiresAt)
        let subject = profile.user?.id.trimmingCharacters(in: .whitespacesAndNewlines).nonEmpty
            ?? profile.username.trimmingCharacters(in: .whitespacesAndNewlines)

        let record = NativeSessionRecord(
            site: site,
            token: token,
            sessionId: profile.sessionId,
            subjectId: subject,
            username: profile.username,
            platform: profile.platform ?? platform,
            deviceLabel: profile.deviceLabel ?? Self.sanitizeDeviceLabel(deviceLabel),
            expiresAt: clampedExpires,
            absoluteExpiresAt: absoluteExpiresAt,
            lastRotatedAt: now,
            totpEnabled: profile.totpEnabled ?? false,
            remainingRecoveryCodes: profile.remainingRecoveryCodes ?? 0,
            reauthExpiresAt: RFC3339Date.parse(profile.reauthExpiresAt)
        )

        try keychain.save(record)
        preferences.lastServerURL = site.base.absoluteString

        // Switch session generation atomically & cancel prior in-flight tasks.
        cancelTrackedTasks()
        expirationTask?.cancel()
        sessionGen &+= 1
        let activeGen = sessionGen
        session = record
        sessionExpiredNotice = nil
        scheduleLocalExpirationCheck(for: record, gen: activeGen)
        onSessionReset?()
        return record
    }

    // MARK: - Authenticated Requests with Generation & Origin Guard

    /// Executes an authenticated API request bound to the captured `(origin, subjectId, sessionGen)` scope.
    public func requestWithScope(
        _ path: String,
        method: String = "GET",
        body: Data? = nil,
        contentType: String = "application/json",
        draftDigest: String? = nil,
        isAuthChallengeEndpoint: Bool = false
    ) async throws -> (data: Data, response: HTTPURLResponse, scope: SessionScope) {
        guard let record = session, let scope = currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        let now = clock()
        guard record.isValid(at: now) else {
            await invalidateCurrentSession(expectedScope: scope, message: "登录已过期，请重新登录。")
            throw APIError.sessionExpired(reason: "expired", message: "登录已过期，请重新登录。")
        }

        let url = try record.site.api(path)
        // Strict origin binding: NEVER send Bearer token if resolved URL disagrees with bound origin.
        guard record.site.contains(url), record.site.matchesOrigin(of: url), record.site.origin == scope.origin else {
            throw APIError.originMismatch
        }

        var req = URLRequest(url: url)
        req.httpMethod = method
        req.httpBody = body
        req.setValue("Bearer \(record.token)", forHTTPHeaderField: "Authorization")
        req.setValue(record.site.origin, forHTTPHeaderField: "Origin")
        req.setValue("application/json, application/problem+json;q=0.9", forHTTPHeaderField: "Accept")
        if body != nil {
            req.setValue(contentType, forHTTPHeaderField: "Content-Type")
        }
        if let draftDigest {
            req.setValue("\"\(draftDigest)\"", forHTTPHeaderField: "If-Match")
        }

        let taskID = UUID()
        let innerTask = Task<(Data, HTTPURLResponse), Error> { [transport] in
            try await transport.send(req)
        }
        activeTaskCancels[taskID] = { innerTask.cancel() }
        defer { activeTaskCancels.removeValue(forKey: taskID) }

        let data: Data
        let response: HTTPURLResponse
        do {
            (data, response) = try await innerTask.value
        } catch let apiError as APIError {
            guard isCurrentScope(scope) else { throw APIError.cancelled }
            throw apiError
        } catch is CancellationError {
            throw APIError.cancelled
        } catch {
            guard isCurrentScope(scope) else { throw APIError.cancelled }
            throw APIError.networkFailure(message: error.localizedDescription)
        }

        // Red-Team C1 critical gate: discard ANY late response (200 OR 401!) from a superseded generation/subject.
        guard isCurrentScope(scope) else {
            throw APIError.cancelled
        }

        if (200..<300).contains(response.statusCode) {
            return (data, response, scope)
        }

        let apiError = APIError.fromHTTP(
            status: response.statusCode,
            data: data,
            headers: response.allHeaderFields,
            isAuthChallengeEndpoint: isAuthChallengeEndpoint
        )

        // Red-Team C1 semantic separation:
        // - 401 totp_required / totp_invalid / invalid_credentials -> DO NOT clear session/cache
        // - 403 reauth_required -> DO NOT clear session/cache
        // - ONLY current-generation terminal 401 session_expired/revoked invalidates session & clears cache.
        if apiError.isTerminalSessionExpiry {
            await invalidateCurrentSession(expectedScope: scope, message: apiError.errorDescription ?? "登录已失效，请重新登录。")
        }
        throw apiError
    }

    public func request(
        _ path: String,
        method: String = "GET",
        body: Data? = nil,
        contentType: String = "application/json",
        draftDigest: String? = nil
    ) async throws -> Data {
        try await requestWithScope(
            path,
            method: method,
            body: body,
            contentType: contentType,
            draftDigest: draftDigest
        ).data
    }

    public func get<T: Decodable & Sendable>(_ type: T.Type, _ path: String) async throws -> T {
        let (data, _, _) = try await requestWithScope(path)
        return try Self.makeDecoder().decode(type, from: data)
    }

    public func getWithScope<T: Decodable & Sendable>(_ type: T.Type, _ path: String) async throws -> (T, SessionScope) {
        let (data, _, scope) = try await requestWithScope(path)
        let decoded = try Self.makeDecoder().decode(type, from: data)
        return (decoded, scope)
    }

    public func writeJSON(_ path: String, _ fields: [String: Any], method: String = "POST") async throws -> Data {
        let body = try JSONSerialization.data(withJSONObject: fields)
        return try await request(path, method: method, body: body)
    }

    // MARK: - 7-Day Foreground Silent Token Rotation

    public func refreshTokenIfNeeded(force: Bool = false) async {
        guard !isRefreshingToken, let record = session, currentScope != nil else { return }
        let now = clock()
        guard force || record.needsSilentRotation(at: now) else { return }

        isRefreshingToken = true
        defer { isRefreshingToken = false }

        do {
            let (data, _, returnedScope) = try await requestWithScope("/api/mobile/auth/refresh", method: "POST")
            guard isCurrentScope(returnedScope), var current = session else { return }
            let profile = try Self.makeDecoder().decode(NativeAuthProfileDTO.self, from: data)
            guard let rotatedToken = profile.token, rotatedToken.hasPrefix("lr_app_") else { return }

            let rotateTime = clock()
            let parsedExpires = RFC3339Date.parse(profile.expiresAt) ?? rotateTime.addingTimeInterval(30 * 86_400)
            // Enforce absolute 90-day hard cap locally in addition to server clamping.
            current.token = rotatedToken
            current.expiresAt = min(parsedExpires, current.absoluteExpiresAt)
            current.lastRotatedAt = rotateTime
            current.totpEnabled = profile.totpEnabled ?? current.totpEnabled
            current.remainingRecoveryCodes = profile.remainingRecoveryCodes ?? current.remainingRecoveryCodes
            current.reauthExpiresAt = RFC3339Date.parse(profile.reauthExpiresAt)

            try keychain.save(current)
            session = current
            scheduleLocalExpirationCheck(for: current, gen: sessionGen)
        } catch {
            // Transient network failures keep the current valid token; terminal 401 was already handled by requestWithScope.
        }
    }

    public func refreshProfile() async throws -> NativeAuthProfileDTO {
        let (profile, scope) = try await getWithScope(NativeAuthProfileDTO.self, "/api/auth/me")
        if isCurrentScope(scope), var current = session {
            current.totpEnabled = profile.totpEnabled ?? current.totpEnabled
            current.remainingRecoveryCodes = profile.remainingRecoveryCodes ?? current.remainingRecoveryCodes
            current.reauthExpiresAt = RFC3339Date.parse(profile.reauthExpiresAt)
            if let exp = RFC3339Date.parse(profile.expiresAt) {
                current.expiresAt = min(exp, current.absoluteExpiresAt)
            }
            try? keychain.save(current)
            session = current
        }
        return profile
    }

    // MARK: - 10-Minute Reauth Window & Automatic Replay

    /// Submits `POST /api/auth/reauth` for the active session.
    /// Wrong password returns `401 invalid_credentials` without clearing the session.
    @discardableResult
    public func reauthenticate(password: String) async throws -> Date {
        let body = try JSONEncoder().encode(["password": password])
        let (data, _, scope) = try await requestWithScope(
            "/api/auth/reauth",
            method: "POST",
            body: body,
            isAuthChallengeEndpoint: true
        )
        guard isCurrentScope(scope) else { throw APIError.cancelled }
        let res = try Self.makeDecoder().decode(ReauthResponseDTO.self, from: data)
        let expires = RFC3339Date.parse(res.reauthExpiresAt) ?? clock().addingTimeInterval(TimeInterval(res.reauthWindowSeconds))
        if var current = session {
            current.reauthExpiresAt = expires
            try? keychain.save(current)
            session = current
        }
        return expires
    }

    /// Executes a high-privilege action. On `403 reauth_required`, opens the 10-minute Reauth Sheet
    /// (preserving session and form state) and replays the operation ONCE after successful verification.
    public func withReauthRetry<T: Sendable>(
        reason: String = "请验证当前账户密码以继续敏感安全操作（10 分钟内有效）。",
        _ operation: @MainActor () async throws -> T
    ) async throws -> T {
        do {
            return try await operation()
        } catch let error as APIError where error.isReauthRequired {
            let window: Int
            if case .reauthRequired(let w, _) = error { window = w } else { window = 600 }
            let verified: Bool
            if let custom = customReauthPrompter {
                verified = await custom(window)
            } else {
                verified = await promptInteractiveReauth(reason: reason, windowSeconds: window)
            }
            guard verified else {
                throw APIError.cancelled
            }
            return try await operation()
        }
    }

    private func promptInteractiveReauth(reason: String, windowSeconds: Int) async -> Bool {
        if let existing = reauthContinuation {
            existing.resume(returning: false)
            reauthContinuation = nil
        }
        pendingReauth = PendingReauthRequest(reason: reason, windowSeconds: windowSeconds)
        return await withCheckedContinuation { continuation in
            self.reauthContinuation = continuation
        }
    }

    public func finishReauthPrompt(succeeded: Bool) {
        pendingReauth = nil
        if let continuation = reauthContinuation {
            reauthContinuation = nil
            continuation.resume(returning: succeeded)
        }
    }

    // MARK: - Security Center APIs (Sessions / TOTP / MCP Tokens)

    public func listActiveSessions() async throws -> [ActiveSessionDTO] {
        try await get(ActiveSessionsResponseDTO.self, "/api/auth/sessions").sessions
    }

    public func revokeSession(id: String, isCurrent: Bool) async throws {
        if isCurrent {
            await logout()
            return
        }
        try await withReauthRetry(reason: "踢出其他活跃设备需要验证当前密码。") {
            _ = try await self.request("/api/auth/sessions/" + mailSegment(id), method: "DELETE")
        }
    }

    public func revokeAllSessions() async throws {
        try await withReauthRetry(reason: "退出全部设备需要验证当前密码。") {
            _ = try await self.request("/api/auth/sessions/revoke-all", method: "POST", body: Data("{}".utf8))
        }
        if let scope = currentScope {
            await invalidateCurrentSession(expectedScope: scope, message: "已退出全部设备，请重新登录。")
        }
    }

    public func getTOTPStatus() async throws -> TOTPStatusDTO {
        let status = try await get(TOTPStatusDTO.self, "/api/auth/totp")
        if var current = session {
            current.totpEnabled = status.enabled
            current.remainingRecoveryCodes = status.remainingRecoveryCodes
            try? keychain.save(current)
            session = current
        }
        return status
    }

    public func startTOTPEnrollment(oldCode: String = "") async throws -> TOTPStartResponseDTO {
        try await withReauthRetry(reason: "配置两步验证需要验证当前密码。") {
            var payload: [String: String] = [:]
            let clean = oldCode.trimmingCharacters(in: .whitespacesAndNewlines)
            if !clean.isEmpty { payload["old_code"] = clean }
            let body = try JSONEncoder().encode(payload)
            let data = try await self.request("/api/auth/totp/start", method: "POST", body: body)
            return try Self.makeDecoder().decode(TOTPStartResponseDTO.self, from: data)
        }
    }

    public func confirmTOTPEnrollment(enrollmentId: String, totpCode: String) async throws -> TOTPRecoveryResponseDTO {
        try await withReauthRetry(reason: "确认启用两步验证需要验证当前密码。") {
            let body = try JSONEncoder().encode([
                "enrollment_id": enrollmentId,
                "totp_code": totpCode.trimmingCharacters(in: .whitespacesAndNewlines)
            ])
            let data = try await self.request("/api/auth/totp/confirm", method: "POST", body: body)
            let res = try Self.makeDecoder().decode(TOTPRecoveryResponseDTO.self, from: data)
            if var current = self.session {
                current.totpEnabled = res.enabled
                current.remainingRecoveryCodes = res.recoveryCodes.count
                try? self.keychain.save(current)
                self.session = current
            }
            return res
        }
    }

    public func regenerateRecoveryCodes(totpCode: String) async throws -> TOTPRecoveryResponseDTO {
        try await withReauthRetry(reason: "重新生成恢复码需要验证当前密码。") {
            let body = try JSONEncoder().encode(["totp_code": totpCode.trimmingCharacters(in: .whitespacesAndNewlines)])
            let data = try await self.request("/api/auth/totp/recovery-codes", method: "POST", body: body)
            let res = try Self.makeDecoder().decode(TOTPRecoveryResponseDTO.self, from: data)
            if var current = self.session {
                current.remainingRecoveryCodes = res.recoveryCodes.count
                try? self.keychain.save(current)
                self.session = current
            }
            return res
        }
    }

    public func disableTOTP(totpCode: String = "", recoveryCode: String = "") async throws {
        try await withReauthRetry(reason: "停用两步验证需要验证当前密码。") {
            var payload: [String: String] = [:]
            let cleanTOTP = totpCode.trimmingCharacters(in: .whitespacesAndNewlines)
            let cleanRec = recoveryCode.trimmingCharacters(in: .whitespacesAndNewlines)
            if !cleanTOTP.isEmpty { payload["totp_code"] = cleanTOTP }
            if !cleanRec.isEmpty { payload["recovery_code"] = cleanRec }
            let body = try JSONEncoder().encode(payload)
            _ = try await self.request("/api/auth/totp/disable", method: "POST", body: body)
            if var current = self.session {
                current.totpEnabled = false
                current.remainingRecoveryCodes = 0
                try? self.keychain.save(current)
                self.session = current
            }
        }
    }

    public func listMCPTokens() async throws -> MCPTokensResponseDTO {
        try await get(MCPTokensResponseDTO.self, "/api/mcp/tokens")
    }

    public func revokeMCPToken(id: String) async throws {
        try await withReauthRetry(reason: "吊销 API 令牌需要验证当前密码。") {
            _ = try await self.request("/api/mcp/tokens/" + mailSegment(id), method: "DELETE")
        }
    }

    // MARK: - Logout & Atomic Invalidation

    public func logout() async {
        let previous = session
        let previousScope = currentScope

        finishReauthPrompt(succeeded: false)
        cancelTrackedTasks()
        expirationTask?.cancel()
        sessionGen &+= 1
        session = nil
        sessionExpiredNotice = nil
        keychain.clear()
        quickLookStore.cleanupAll()
        if let previousScope {
            await cacheStore.clearPartition(origin: previousScope.origin, subjectId: previousScope.subjectId)
            await contactIndex.clearPartition(origin: previousScope.origin, subjectId: previousScope.subjectId)
        }
        onSessionReset?()

        // Best-effort remote revocation using the old token.
        if let previous, let url = try? previous.site.api("/api/mobile/auth/logout") {
            var req = URLRequest(url: url)
            req.httpMethod = "POST"
            req.setValue("Bearer \(previous.token)", forHTTPHeaderField: "Authorization")
            req.setValue(previous.site.origin, forHTTPHeaderField: "Origin")
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = Data("{}".utf8)
            _ = try? await transport.send(req)
        }
    }

    public func invalidateCurrentSession(expectedScope: SessionScope, message: String) async {
        // Strict C1 check: never invalidate if session has already rotated/switched.
        guard isCurrentScope(expectedScope) else { return }

        finishReauthPrompt(succeeded: false)
        cancelTrackedTasks()
        expirationTask?.cancel()
        sessionGen &+= 1
        session = nil
        sessionExpiredNotice = message
        keychain.clear()
        quickLookStore.cleanupAll()
        await cacheStore.clearPartition(origin: expectedScope.origin, subjectId: expectedScope.subjectId)
        await contactIndex.clearPartition(origin: expectedScope.origin, subjectId: expectedScope.subjectId)
        onSessionReset?()
    }

    public func clearLocalCaches() async {
        guard let scope = currentScope else { return }
        await cacheStore.clearPartition(origin: scope.origin, subjectId: scope.subjectId)
        await contactIndex.clearPartition(origin: scope.origin, subjectId: scope.subjectId)
        quickLookStore.cleanupAll()
    }

    public func clearSessionExpiredNotice() {
        sessionExpiredNotice = nil
    }

    private func cancelTrackedTasks() {
        let cancels = activeTaskCancels.values
        activeTaskCancels.removeAll()
        for cancel in cancels {
            cancel()
        }
    }

    private func scheduleLocalExpirationCheck(for record: NativeSessionRecord, gen: UInt64) {
        expirationTask?.cancel()
        let deadline = min(record.expiresAt, record.absoluteExpiresAt)
        let delay = max(1, deadline.timeIntervalSince(clock()))
        // Avoid overflow on huge sleep intervals (cap single sleep at 24h; foreground check handles refresh).
        let capped = min(delay, 24 * 60 * 60)
        expirationTask = Task { [weak self] in
            try? await Task.sleep(for: .seconds(capped))
            guard !Task.isCancelled, let self, self.sessionGen == gen,
                  let current = self.session, let scope = self.currentScope else { return }
            if !current.isValid(at: self.clock()) {
                await self.invalidateCurrentSession(expectedScope: scope, message: "登录已过期，请重新登录。")
            }
        }
    }

    public static func makeDecoder() -> JSONDecoder {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return decoder
    }
}

private extension String {
    var nonEmpty: String? { isEmpty ? nil : self }
}
