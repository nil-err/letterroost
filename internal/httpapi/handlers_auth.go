package httpapi

import (
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mcp"
)

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	TOTPCode string `json:"totp_code"`
}

type credentials struct {
	loginRequest
	Recovery string `json:"recovery_code"`
	Platform string `json:"platform"`
	Label    string `json:"device_label"`
}

func (s *Server) allowed(w http.ResponseWriter, r *http.Request, event string) bool {
	ip := auth.ClientIPFrom(r, s.cfg.TrustedProxies...)
	ok, wait := s.limiter.Allow(ip)
	if ok {
		ok, wait = s.factor.attempts.Allow("login")
	}
	if ok {
		return true
	}
	seconds := max(1, int(wait.Round(time.Second).Seconds()))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	s.audit(r, current(r), event, "rate_limited")
	writeJSON(w, 429, map[string]any{"code": "rate_limited", "error": "rate_limited", "message": "too many failed login attempts", "retry_after_seconds": seconds, "details": map[string]int{"retry_after_seconds": seconds}})
	return false
}

func (s *Server) deny(w http.ResponseWriter, r *http.Request, event, code, msg string) {
	s.limiter.RecordFailure(auth.ClientIPFrom(r, s.cfg.TrustedProxies...))
	s.factor.attempts.RecordFailure("login")
	s.audit(r, current(r), event, code)
	failure(w, 401, code, msg)
}

func (s *Server) passwordOK(w http.ResponseWriter, r *http.Request, event, user, password string) bool {
	if !s.allowed(w, r, event) {
		return false
	}
	userMatch := subtle.ConstantTimeCompare([]byte(strings.TrimSpace(user)), []byte(s.cfg.AdminUser))
	pass, err := auth.VerifyPassword(password, s.cfg.AdminPasswordHash)
	if err != nil {
		unavailable(w)
		return false
	}
	if userMatch != 1 || !pass {
		s.deny(w, r, event, "invalid_credentials", "invalid username or password")
		return false
	}
	return true
}

func (s *Server) resetLogin(r *http.Request) {
	s.limiter.Reset(auth.ClientIPFrom(r, s.cfg.TrustedProxies...))
	s.factor.attempts.Reset("login")
}

var errInvalidCode = errors.New("invalid code")
var errMissingCode = errors.New("missing code")

func (s *Server) verifyCode(tx *sql.Tx, f *factorState, otp, recovery string) error {
	if otp == "" && recovery == "" {
		return errMissingCode
	}
	if recovery != "" {
		if otp != "" {
			return errInvalidCode
		}
		norm := strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(recovery)), "-", "")
		res, err := tx.Exec(`UPDATE totp_recovery_codes SET used_at=? WHERE username=? AND code_hash=? AND used_at IS NULL`, db.FormatTime(s.now()), s.cfg.AdminUser, mcp.HashToken(norm))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errInvalidCode
		}
		return nil
	}
	step, ok := auth.MatchTOTP(f.Secret, otp, s.now())
	if !ok || step <= f.LastStep {
		return errInvalidCode
	}
	f.LastStep = step
	return nil
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req credentials
	if !strictJSON(w, r, &req) {
		return
	}
	c := &session{kind: "web", platform: "web", label: "Web"}
	// Classify only known products. Never reflect an arbitrary User-Agent into the device list.
	for _, product := range []string{"Edg", "Firefox", "Chrome", "Safari"} {
		if strings.Contains(r.UserAgent(), product+"/") {
			c.label = product
			break
		}
	}
	if r.URL.Path == "/api/mobile/auth/login" {
		c.kind = "mobile"
		c.platform = req.Platform
		c.label = strings.TrimSpace(req.Label)
		if (c.platform != "ios" && c.platform != "macos") || len(c.label) > 120 || strings.IndexFunc(c.label, unicode.IsControl) >= 0 {
			writeError(w, 400, "invalid platform or device_label")
			return
		}
		if c.label == "" {
			c.label = map[string]string{"ios": "iOS App", "macos": "macOS App"}[c.platform]
		}
	}
	s.factor.mu.Lock()
	defer s.factor.mu.Unlock()
	if !s.passwordOK(w, r, "login", req.Username, req.Password) {
		return
	}
	var raw string
	var recovery bool
	err := s.store.WithTx(r.Context(), func(tx *sql.Tx) error {
		f, err := s.factor.readFrom(tx)
		if err != nil {
			return err
		}
		if f.PasswordFingerprint != s.factor.passwordFingerprint(s.cfg.AdminPasswordHash) {
			return errFactor
		}
		if f.Secret != "" {
			if err = s.verifyCode(tx, &f, req.TOTPCode, req.Recovery); err != nil {
				return err
			}
			recovery = req.Recovery != ""
			if !recovery {
				if err = s.factor.saveTo(tx, f); err != nil {
					return err
				}
			}
		}
		c.Epoch = f.Epoch
		raw, err = s.issue(r, tx, c)
		return err
	})
	switch err {
	case errMissingCode:
		s.deny(w, r, "login", "totp_required", "totp code is required")
		return
	case errInvalidCode:
		s.deny(w, r, "login", "totp_invalid", "invalid totp code")
		return
	case nil:
	default:
		unavailable(w)
		return
	}
	s.resetLogin(r)
	s.audit(r, c, "login", "")
	if recovery {
		s.audit(r, c, "totp_recovery_used", "")
	}
	if c.kind == "web" {
		s.sessions.SetCookie(w, r, raw)
		raw = ""
	}
	s.profile(w, r, c, raw, recovery)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	s.profile(w, r, current(r), "", false)
}

func (s *Server) profile(w http.ResponseWriter, r *http.Request, c *session, raw string, used bool) {
	f, err := s.factor.read()
	var count int
	if err != nil || s.store.DB().QueryRowContext(r.Context(), "SELECT count(*) FROM totp_recovery_codes WHERE username=? AND used_at IS NULL", c.Username).Scan(&count) != nil {
		unavailable(w)
		return
	}
	if r.URL.Path == "/api/auth/totp" {
		writeJSON(w, 200, map[string]any{"enabled": f.Secret != "", "confirmed_at": f.ConfirmedAt, "remaining_recovery_codes": count})
		return
	}
	body := map[string]any{
		"authenticated": true, "username": c.Username,
		"user":       map[string]string{"id": c.Username, "username": c.Username},
		"session_id": c.Nonce, "platform": c.platform, "session_kind": c.kind, "device_label": c.label,
		"totp_enabled": f.Secret != "", "recovery_code_used": used, "remaining_recovery_codes": count,
		"reauth_expires_at": c.reauth, "expires_at": time.Unix(c.ExpiresAt, 0).UTC(), "absolute_expires_at": c.absolute,
	}
	if c.kind == "mobile" {
		body["session_kind"] = "native"
	}
	if raw != "" {
		body["token"] = raw
	}
	writeJSON(w, 200, body)
}

func (s *Server) handleReauth(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if !strictJSON(w, r, &req) {
		return
	}
	c := current(r)
	s.factor.mu.Lock()
	defer s.factor.mu.Unlock()
	if !s.passwordOK(w, r, "reauth", c.Username, req.Password) {
		return
	}
	now := s.now().UTC()
	until := now.Add(reauthWindow)
	oldNonce := c.Nonce
	var raw string
	err := s.store.WithTx(r.Context(), func(tx *sql.Tx) error {
		if err := s.live(tx, c); err != nil {
			return err
		}
		if c.legacy {
			if err := db.RevokeSession(r.Context(), tx, c.Nonce, c.absolute); err != nil {
				return err
			}
			c.reauth = &until
			c.label = "Web"
			// Retain the signed cookie’s original deadline during migration.
			var err error
			raw, err = s.issue(r, tx, c)
			return err
		}
		_, err := tx.Exec("UPDATE sessions SET reauthed_at=? WHERE id=?", db.FormatTime(now), c.Nonce)
		return err
	})
	if err != nil {
		unavailable(w)
		return
	}
	if raw != "" {
		s.factor.recordRevoked(oldNonce, c.absolute)
		s.sessions.SetCookieUntil(w, r, raw, c.absolute)
	}
	s.resetLogin(r)
	s.audit(r, c, "reauth", "")
	writeJSON(w, 200, map[string]any{"reauthed": true, "reauth_expires_at": until, "reauth_window_seconds": 600})
}
