import Foundation

public struct PendingReauthRequest: Identifiable, Equatable, Sendable {
    public let id: UUID
    public let hostID: String
    public let scope: SessionScope?
    public let reason: String
    public let windowSeconds: Int

    public init(
        id: UUID = UUID(),
        hostID: String = "root",
        scope: SessionScope? = nil,
        reason: String,
        windowSeconds: Int
    ) {
        self.id = id
        self.hostID = hostID
        self.scope = scope
        self.reason = reason
        self.windowSeconds = windowSeconds
    }
}

/// Central authentication, token lifecycle, 401 semantic separation, and Red-Team C1 `(origin, subjectId, sessionGen)` coordinator.
/// - P0 fix: Supports explicit `expectedScope` enforcement + registered cancellable external tasks (e.g. composer uploads).
/// - P1-1 fix: Monotonic `loginSequence` guards concurrent logins/logouts so older responses never overwrite Keychain or session.
/// - P1-2 fix: Tracks `tokenVersion` + coalesced `activeRotationTask` so new requests await rotation and pre-rotation 401 never wipes rotated token.
/// - P1-3 fix: Reauth `401 session_expired` / `session_invalid` triggers terminal session invalidation instead of "wrong password".
/// - P1-4 fix: Topmost presentation host stack (`reauthHostStack`) prevents sheet collision inside Settings & supports macOS standalone Settings window.
/// - P1-11 fix: Calls `cacheStore.revoke(scope:)` & `contactIndex.revoke(scope:)` on logout/invalidation.
@MainActor
@Observable
public final class SessionCoordinator {
    public private(set) var session: NativeSessionRecord?
    public private(set) var sessionGen: UInt64 = 0
    public private(set) var tokenVersion: UInt64 = 0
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

    private var loginSequence: UInt64 = 0
    private var activeTaskCancels: [UUID: @Sendable () -> Void] = [:]
    private var activeRotationTask: Task<Void, Never>?
    private var activeRotationID: UUID?
    private var rotationWaiters: [UUID: CheckedContinuation<Void, Error>] = [:]
    private var reauthHostStack: [String] = ["root"]
    private var reauthContinuation: CheckedContinuation<Bool, Never>?
    private var expirationTask: Task<Void, Never>?

    public var isAuthenticated: Bool { session != nil }

    public var currentReauthHostID: String {
        reauthHostStack.last ?? "root"
    }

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
            self.tokenVersion = 1
            self.session = restored
            scheduleLocalExpirationCheck(for: restored, gen: 1)
        }
    }

    // MARK: - Scope & Task Tracking (P0 / Red-Team C1)

    public func isCurrentScope(_ scope: SessionScope) -> Bool {
        guard let session else { return false }
        return scope.sessionGen == sessionGen &&
               scope.origin == session.site.origin &&
               scope.subjectId == session.subjectId &&
               scope.sessionId == session.sessionId
    }

    @discardableResult
    public func registerCancellableTask(_ cancel: @escaping @Sendable () -> Void) -> UUID {
        let id = UUID()
        activeTaskCancels[id] = cancel
        return id
    }

    public func unregisterCancellableTask(_ id: UUID) {
        activeTaskCancels.removeValue(forKey: id)
    }

    // MARK: - Reauth Presentation Host Stack (P1-4)

    public func pushReauthHost(_ hostID: String) {
        reauthHostStack.removeAll { $0 == hostID }
        reauthHostStack.append(hostID)
    }

    public func popReauthHost(_ hostID: String) {
        reauthHostStack.removeAll { $0 == hostID }
        if reauthHostStack.isEmpty {
            reauthHostStack = ["root"]
        }
        if let pending = pendingReauth, pending.hostID == hostID {
            finishReauthPrompt(requestID: pending.id, succeeded: false)
        }
    }

    private func awaitRotationIfNeeded() async throws {
        guard activeRotationTask != nil else { return }
        guard !Task.isCancelled else { throw APIError.cancelled }
        let waiterID = UUID()
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                if Task.isCancelled {
                    continuation.resume(throwing: APIError.cancelled)
                    return
                }
                if activeRotationTask == nil {
                    continuation.resume(returning: ())
                    return
                }
                rotationWaiters[waiterID] = continuation
            }
        } onCancel: {
            Task { @MainActor [weak self] in
                self?.cancelRotationWaiter(waiterID)
            }
        }
    }

    private func cancelRotationWaiter(_ id: UUID) {
        if let cont = rotationWaiters.removeValue(forKey: id) {
            cont.resume(throwing: APIError.cancelled)
        }
    }

    private func resumeRotationWaiters(error: Error? = nil) {
        let waiters = rotationWaiters
        rotationWaiters.removeAll()
        for (_, cont) in waiters {
            if let error {
                cont.resume(throwing: error)
            } else {
                cont.resume(returning: ())
            }
        }
    }

    // MARK: - Native Direct Login (`lr_app_`) with Monotonic Sequence Guard (P1-1)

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
    /// - P1-1: Monotonic `loginSequence` ensures superseded concurrent logins NEVER write Keychain or overwrite newer sessions.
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

        loginSequence &+= 1
        let attemptSeq = loginSequence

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

        guard !Task.isCancelled else {
            throw APIError.cancelled
        }
        let innerTask = Task<(Data, HTTPURLResponse), Error> { [transport] in
            try Task.checkCancellation()
            return try await transport.send(req)
        }
        let taskID = registerCancellableTask { innerTask.cancel() }
        defer { unregisterCancellableTask(taskID) }

        let (data, response): (Data, HTTPURLResponse)
        do {
            (data, response) = try await withTaskCancellationHandler {
                try await innerTask.value
            } onCancel: {
                innerTask.cancel()
            }
        } catch let apiError as APIError {
            guard attemptSeq == loginSequence else { throw APIError.cancelled }
            throw apiError
        } catch is CancellationError {
            throw APIError.cancelled
        } catch {
            guard attemptSeq == loginSequence else { throw APIError.cancelled }
            throw APIError.networkFailure(message: error.localizedDescription)
        }

        // P1-1 gate: discard any superseded concurrent login BEFORE touching Keychain or session!
        guard attemptSeq == loginSequence, !Task.isCancelled else {
            throw APIError.cancelled
        }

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

        guard attemptSeq == loginSequence, !Task.isCancelled else {
            throw APIError.cancelled
        }

        // Revoke any previous session's in-flight work before committing the new session.
        let previousScope = currentScope
        try keychain.save(record)
        preferences.lastServerURL = site.base.absoluteString

        finishReauthPrompt(succeeded: false)
        cancelTrackedTasks()
        activeRotationTask?.cancel()
        activeRotationTask = nil
        activeRotationID = nil
        isRefreshingToken = false
        resumeRotationWaiters(error: APIError.cancelled)
        expirationTask?.cancel()
        sessionGen &+= 1
        tokenVersion &+= 1
        let activeGen = sessionGen
        session = record
        sessionExpiredNotice = nil
        scheduleLocalExpirationCheck(for: record, gen: activeGen)
        if let previousScope, previousScope.sessionId != record.sessionId {
            await cacheStore.revoke(scope: previousScope)
            await contactIndex.revoke(scope: previousScope)
        }
        onSessionReset?()
        return record
    }

    // MARK: - Authenticated Requests with Scope, Origin & Token-Version Guard (P0, P1-2, P1-3)

    /// Executes an authenticated API request bound to `(origin, subjectId, sessionGen, tokenVersion)`.
    /// - P0: When `expectedScope` is supplied, validates `isCurrentScope(expectedScope)` before building/sending.
    /// - P1-2: Awaits any in-flight token rotation before dispatching AND before acting on terminal 401;
    ///   old-`tokenVersion` late 401 NEVER invalidates the newer rotated token.
    public func requestWithScope(
        _ path: String,
        method: String = "GET",
        body: Data? = nil,
        contentType: String = "application/json",
        draftDigest: String? = nil,
        expectedScope: SessionScope? = nil,
        isAuthChallengeEndpoint: Bool = false
    ) async throws -> (data: Data, response: HTTPURLResponse, scope: SessionScope) {
        try await performRequestWithScope(
            path,
            method: method,
            body: body,
            contentType: contentType,
            draftDigest: draftDigest,
            expectedScope: expectedScope,
            isAuthChallengeEndpoint: isAuthChallengeEndpoint,
            isTokenRefreshRequest: false,
            allowRotationRetry: true
        )
    }

    private func performRequestWithScope(
        _ path: String,
        method: String,
        body: Data?,
        contentType: String,
        draftDigest: String?,
        expectedScope: SessionScope?,
        isAuthChallengeEndpoint: Bool,
        isTokenRefreshRequest: Bool,
        allowRotationRetry: Bool
    ) async throws -> (data: Data, response: HTTPURLResponse, scope: SessionScope) {
        // P0 & P1-7 critical gate: reject cancelled callers and freeze target scope BEFORE ANY `await`!
        guard !Task.isCancelled else {
            throw APIError.cancelled
        }
        guard let frozenScope = expectedScope ?? currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        guard isCurrentScope(frozenScope) else {
            throw APIError.cancelled
        }

        // P1-2: Coalesce new requests behind any in-flight token rotation so they use the fresh token.
        if !isTokenRefreshRequest, activeRotationTask != nil {
            try await awaitRotationIfNeeded()
        }

        // P0 critical gate: re-verify cancellation AND frozenScope AFTER rotation wait before building/sending!
        guard !Task.isCancelled,
              isCurrentScope(frozenScope),
              let record = session,
              let scope = currentScope,
              scope == frozenScope else {
            throw APIError.cancelled
        }

        let capturedTokenVersion = tokenVersion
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

        // P1-7 critical gate: never start transport if already cancelled; propagate outer cancellation to URLSession!
        guard !Task.isCancelled else {
            throw APIError.cancelled
        }
        let innerTask = Task<(Data, HTTPURLResponse), Error> { [transport] in
            try Task.checkCancellation()
            return try await transport.send(req)
        }
        let taskID = registerCancellableTask { innerTask.cancel() }
        defer { unregisterCancellableTask(taskID) }

        let data: Data
        let response: HTTPURLResponse
        do {
            (data, response) = try await withTaskCancellationHandler {
                try await innerTask.value
            } onCancel: {
                innerTask.cancel()
            }
        } catch let apiError as APIError {
            guard !Task.isCancelled, isCurrentScope(scope) else { throw APIError.cancelled }
            throw apiError
        } catch is CancellationError {
            throw APIError.cancelled
        } catch {
            guard !Task.isCancelled, isCurrentScope(scope) else { throw APIError.cancelled }
            throw APIError.networkFailure(message: error.localizedDescription)
        }

        // Red-Team C1 critical gate: discard ANY late response (200 OR 401!) from a superseded generation/subject.
        guard !Task.isCancelled, isCurrentScope(scope) else {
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

        if apiError.isTerminalSessionExpiry {
            // P1-2 critical gate: if a token rotation is currently in flight, wait for it to finish
            // before deciding whether this 401 was caused by the rotated-away old token!
            if !isTokenRefreshRequest, activeRotationTask != nil {
                try? await awaitRotationIfNeeded()
            }
            guard !Task.isCancelled, isCurrentScope(scope) else {
                throw APIError.cancelled
            }
            // If tokenVersion advanced while this request was in flight, this 401 belongs to the
            // OLD token that Go's in-place refresh replaced -> NEVER invalidate the new token!
            if !isTokenRefreshRequest && capturedTokenVersion != tokenVersion {
                let upper = method.uppercased()
                if allowRotationRetry && (upper == "GET" || upper == "HEAD") {
                    return try await performRequestWithScope(
                        path,
                        method: method,
                        body: body,
                        contentType: contentType,
                        draftDigest: draftDigest,
                        expectedScope: scope,
                        isAuthChallengeEndpoint: isAuthChallengeEndpoint,
                        isTokenRefreshRequest: false,
                        allowRotationRetry: false
                    )
                }
                throw APIError.cancelled
            }
            await invalidateCurrentSession(expectedScope: scope, message: apiError.errorDescription ?? "登录已失效，请重新登录。")
        }
        throw apiError
    }

    public func request(
        _ path: String,
        method: String = "GET",
        body: Data? = nil,
        contentType: String = "application/json",
        draftDigest: String? = nil,
        expectedScope: SessionScope? = nil
    ) async throws -> Data {
        try await requestWithScope(
            path,
            method: method,
            body: body,
            contentType: contentType,
            draftDigest: draftDigest,
            expectedScope: expectedScope
        ).data
    }

    public func get<T: Decodable & Sendable>(_ type: T.Type, _ path: String, expectedScope: SessionScope? = nil) async throws -> T {
        let (data, _, _) = try await requestWithScope(path, expectedScope: expectedScope)
        return try Self.makeDecoder().decode(type, from: data)
    }

    public func getWithScope<T: Decodable & Sendable>(_ type: T.Type, _ path: String, expectedScope: SessionScope? = nil) async throws -> (T, SessionScope) {
        let (data, _, scope) = try await requestWithScope(path, expectedScope: expectedScope)
        let decoded = try Self.makeDecoder().decode(type, from: data)
        return (decoded, scope)
    }

    public func writeJSON(
        _ path: String,
        _ fields: [String: Any],
        method: String = "POST",
        expectedScope: SessionScope? = nil
    ) async throws -> Data {
        let body = try JSONSerialization.data(withJSONObject: fields)
        return try await request(path, method: method, body: body, expectedScope: expectedScope)
    }

    // MARK: - 7-Day Foreground Silent Token Rotation (P1-2 Coalesced)

    public func refreshTokenIfNeeded(force: Bool = false) async {
        if activeRotationTask != nil {
            try? await awaitRotationIfNeeded()
            return
        }
        guard let record = session, let scope = currentScope else { return }
        let now = clock()
        guard force || record.needsSilentRotation(at: now) else { return }

        let capturedTokenVersion = tokenVersion
        let rotationID = UUID()
        isRefreshingToken = true
        activeRotationID = rotationID
        let rotationTask = Task { @MainActor [weak self] in
            guard let self else { return }
            defer {
                if self.activeRotationID == rotationID {
                    self.isRefreshingToken = false
                    self.activeRotationTask = nil
                    self.activeRotationID = nil
                    self.resumeRotationWaiters()
                }
            }
            do {
                let (data, _, returnedScope) = try await self.performRequestWithScope(
                    "/api/mobile/auth/refresh",
                    method: "POST",
                    body: nil,
                    contentType: "application/json",
                    draftDigest: nil,
                    expectedScope: scope,
                    isAuthChallengeEndpoint: false,
                    isTokenRefreshRequest: true,
                    allowRotationRetry: false
                )
                guard !Task.isCancelled,
                      self.isCurrentScope(returnedScope),
                      self.tokenVersion == capturedTokenVersion,
                      var current = self.session else {
                    return
                }
                let profile = try Self.makeDecoder().decode(NativeAuthProfileDTO.self, from: data)
                guard let rotatedToken = profile.token, rotatedToken.hasPrefix("lr_app_") else { return }

                let rotateTime = self.clock()
                let parsedExpires = RFC3339Date.parse(profile.expiresAt) ?? rotateTime.addingTimeInterval(30 * 86_400)
                // Enforce absolute 90-day hard cap locally in addition to server clamping.
                current.token = rotatedToken
                current.expiresAt = min(parsedExpires, current.absoluteExpiresAt)
                current.lastRotatedAt = rotateTime
                current.totpEnabled = profile.totpEnabled ?? current.totpEnabled
                current.remainingRecoveryCodes = profile.remainingRecoveryCodes ?? current.remainingRecoveryCodes
                current.reauthExpiresAt = RFC3339Date.parse(profile.reauthExpiresAt)

                try self.keychain.save(current)
                self.tokenVersion &+= 1
                self.session = current
                self.scheduleLocalExpirationCheck(for: current, gen: self.sessionGen)
            } catch {
                // Transient network failures keep the current valid token; terminal 401 was already handled.
            }
        }
        activeRotationTask = rotationTask
        await rotationTask.value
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

    // MARK: - 10-Minute Reauth Window & Automatic Replay (P1-3, P1-4)

    /// Submits `POST /api/auth/reauth` for the frozen session scope.
    /// - P0 fix: Freezes `frozenScope` BEFORE any await so credentials can NEVER cross servers during rotation.
    /// - Wrong password (`401 invalid_credentials`) throws `.invalidCredentials` without clearing session.
    /// - Revoked/expired session (`401 session_expired` / `session_invalid`) triggers terminal session invalidation!
    @discardableResult
    public func reauthenticate(password: String, expectedScope: SessionScope? = nil) async throws -> Date {
        guard !Task.isCancelled else { throw APIError.cancelled }
        guard let frozenScope = expectedScope ?? currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        guard isCurrentScope(frozenScope) else { throw APIError.cancelled }

        let body = try JSONEncoder().encode(["password": password])
        let (data, _, scope) = try await requestWithScope(
            "/api/auth/reauth",
            method: "POST",
            body: body,
            expectedScope: frozenScope,
            isAuthChallengeEndpoint: true
        )
        guard isCurrentScope(frozenScope), scope == frozenScope else { throw APIError.cancelled }
        let res = try Self.makeDecoder().decode(ReauthResponseDTO.self, from: data)
        let expires = RFC3339Date.parse(res.reauthExpiresAt) ?? clock().addingTimeInterval(TimeInterval(res.reauthWindowSeconds))
        if isCurrentScope(frozenScope), var current = session {
            current.reauthExpiresAt = expires
            try? keychain.save(current)
            session = current
        }
        return expires
    }

    /// Executes a high-privilege action bound to a frozen `SessionScope`. On `403 reauth_required`,
    /// opens the 10-minute Reauth Sheet on the topmost presentation host and replays ONCE strictly
    /// within the same `frozenScope`.
    public func withReauthRetry<T: Sendable>(
        reason: String = "请验证当前账户密码以继续敏感安全操作（10 分钟内有效）。",
        expectedScope: SessionScope? = nil,
        _ operation: @MainActor (SessionScope) async throws -> T
    ) async throws -> T {
        guard !Task.isCancelled else { throw APIError.cancelled }
        guard let frozenScope = expectedScope ?? currentScope else {
            throw APIError.sessionExpired(reason: "missing", message: "请先登录。")
        }
        guard isCurrentScope(frozenScope) else { throw APIError.cancelled }

        do {
            return try await operation(frozenScope)
        } catch let error as APIError where error.isReauthRequired {
            guard !Task.isCancelled, isCurrentScope(frozenScope) else {
                throw APIError.cancelled
            }
            let window: Int
            if case .reauthRequired(let w, _) = error { window = w } else { window = 600 }
            let verified: Bool
            if let custom = customReauthPrompter {
                verified = await custom(window)
            } else {
                verified = await promptInteractiveReauth(reason: reason, windowSeconds: window, scope: frozenScope)
            }
            guard verified, !Task.isCancelled, isCurrentScope(frozenScope) else {
                throw APIError.cancelled
            }
            return try await operation(frozenScope)
        }
    }

    private func promptInteractiveReauth(reason: String, windowSeconds: Int, scope: SessionScope) async -> Bool {
        if let existing = reauthContinuation {
            existing.resume(returning: false)
            reauthContinuation = nil
        }
        pendingReauth = PendingReauthRequest(
            hostID: currentReauthHostID,
            scope: scope,
            reason: reason,
            windowSeconds: windowSeconds
        )
        return await withCheckedContinuation { continuation in
            self.reauthContinuation = continuation
        }
    }

    public func finishReauthPrompt(requestID: UUID? = nil, succeeded: Bool) {
        if let requestID, pendingReauth?.id != requestID {
            return
        }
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
        try await withReauthRetry(reason: "踢出其他活跃设备需要验证当前密码。") { scope in
            _ = try await self.request("/api/auth/sessions/" + mailSegment(id), method: "DELETE", expectedScope: scope)
        }
    }

    public func revokeAllSessions() async throws {
        let frozenScope = try await withReauthRetry(reason: "退出全部设备需要验证当前密码。") { scope -> SessionScope in
            _ = try await self.request("/api/auth/sessions/revoke-all", method: "POST", body: Data("{}".utf8), expectedScope: scope)
            return scope
        }
        await invalidateCurrentSession(expectedScope: frozenScope, message: "已退出全部设备，请重新登录。")
    }

    public func getTOTPStatus() async throws -> TOTPStatusDTO {
        let (status, scope) = try await getWithScope(TOTPStatusDTO.self, "/api/auth/totp")
        if isCurrentScope(scope), var current = session {
            current.totpEnabled = status.enabled
            current.remainingRecoveryCodes = status.remainingRecoveryCodes
            try? keychain.save(current)
            session = current
        }
        return status
    }

    public func startTOTPEnrollment(oldCode: String = "") async throws -> TOTPStartResponseDTO {
        try await withReauthRetry(reason: "配置两步验证需要验证当前密码。") { scope in
            var payload: [String: String] = [:]
            let clean = oldCode.trimmingCharacters(in: .whitespacesAndNewlines)
            if !clean.isEmpty { payload["old_code"] = clean }
            let body = try JSONEncoder().encode(payload)
            let data = try await self.request("/api/auth/totp/start", method: "POST", body: body, expectedScope: scope)
            return try Self.makeDecoder().decode(TOTPStartResponseDTO.self, from: data)
        }
    }

    public func confirmTOTPEnrollment(enrollmentId: String, totpCode: String) async throws -> TOTPRecoveryResponseDTO {
        try await withReauthRetry(reason: "确认启用两步验证需要验证当前密码。") { scope in
            let body = try JSONEncoder().encode([
                "enrollment_id": enrollmentId,
                "totp_code": totpCode.trimmingCharacters(in: .whitespacesAndNewlines)
            ])
            let data = try await self.request("/api/auth/totp/confirm", method: "POST", body: body, expectedScope: scope)
            let res = try Self.makeDecoder().decode(TOTPRecoveryResponseDTO.self, from: data)
            if self.isCurrentScope(scope), var current = self.session {
                current.totpEnabled = res.enabled
                current.remainingRecoveryCodes = res.recoveryCodes.count
                try? self.keychain.save(current)
                self.session = current
            }
            return res
        }
    }

    public func regenerateRecoveryCodes(totpCode: String) async throws -> TOTPRecoveryResponseDTO {
        try await withReauthRetry(reason: "重新生成恢复码需要验证当前密码。") { scope in
            let body = try JSONEncoder().encode(["totp_code": totpCode.trimmingCharacters(in: .whitespacesAndNewlines)])
            let data = try await self.request("/api/auth/totp/recovery-codes", method: "POST", body: body, expectedScope: scope)
            let res = try Self.makeDecoder().decode(TOTPRecoveryResponseDTO.self, from: data)
            if self.isCurrentScope(scope), var current = self.session {
                current.remainingRecoveryCodes = res.recoveryCodes.count
                try? self.keychain.save(current)
                self.session = current
            }
            return res
        }
    }

    public func disableTOTP(totpCode: String = "", recoveryCode: String = "") async throws {
        try await withReauthRetry(reason: "停用两步验证需要验证当前密码。") { scope in
            var payload: [String: String] = [:]
            let cleanTOTP = totpCode.trimmingCharacters(in: .whitespacesAndNewlines)
            let cleanRec = recoveryCode.trimmingCharacters(in: .whitespacesAndNewlines)
            if !cleanTOTP.isEmpty { payload["totp_code"] = cleanTOTP }
            if !cleanRec.isEmpty { payload["recovery_code"] = cleanRec }
            let body = try JSONEncoder().encode(payload)
            _ = try await self.request("/api/auth/totp/disable", method: "POST", body: body, expectedScope: scope)
            if self.isCurrentScope(scope), var current = self.session {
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
        try await withReauthRetry(reason: "吊销 API 令牌需要验证当前密码。") { scope in
            _ = try await self.request("/api/mcp/tokens/" + mailSegment(id), method: "DELETE", expectedScope: scope)
        }
    }

    // MARK: - Logout & Atomic Invalidation (P1-1, P1-11)

    public func logout() async {
        let previous = session
        let previousScope = currentScope

        loginSequence &+= 1
        finishReauthPrompt(succeeded: false)
        cancelTrackedTasks()
        activeRotationTask?.cancel()
        activeRotationTask = nil
        activeRotationID = nil
        isRefreshingToken = false
        resumeRotationWaiters(error: APIError.cancelled)
        expirationTask?.cancel()
        sessionGen &+= 1
        tokenVersion &+= 1
        session = nil
        sessionExpiredNotice = nil
        keychain.clear()
        quickLookStore.cleanupAll()
        if let previousScope {
            await cacheStore.revoke(scope: previousScope)
            await contactIndex.revoke(scope: previousScope)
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

        loginSequence &+= 1
        finishReauthPrompt(succeeded: false)
        cancelTrackedTasks()
        activeRotationTask?.cancel()
        activeRotationTask = nil
        activeRotationID = nil
        isRefreshingToken = false
        resumeRotationWaiters(error: APIError.cancelled)
        expirationTask?.cancel()
        sessionGen &+= 1
        tokenVersion &+= 1
        session = nil
        sessionExpiredNotice = message
        keychain.clear()
        quickLookStore.cleanupAll()
        await cacheStore.revoke(scope: expectedScope)
        await contactIndex.revoke(scope: expectedScope)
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
