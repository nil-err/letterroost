package httpapi

import (
	"crypto/subtle"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/db"
)

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	TOTPCode string `json:"totp_code"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := auth.ClientIPFrom(r, s.cfg.TrustedProxies...)
	if allowed, retryAfter := s.limiter.Allow(ip); !allowed {
		secs := int(retryAfter.Round(time.Second).Seconds())
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "too many failed login attempts; please try again later",
			"retry_after_seconds": secs,
		})
		return
	}

	var req loginRequest
	form := r.URL.Path == "/oauth/authorize" || r.URL.Path == "/client-web/devices" || r.URL.Path == "/client-web/send"
	if form {
		r.Body = http.MaxBytesReader(w, r.Body, 16384)
		if r.ParseForm() != nil || len(r.PostForm) != 3 || r.Header.Get("Origin") == "" || !auth.CheckCSRFWithProxies(r, nil, s.cfg.TrustedProxies) {
			writeError(w, 403, "invalid login")
			return
		}
		req = loginRequest{Username: r.PostForm.Get("username"), Password: r.PostForm.Get("password"), TOTPCode: r.PostForm.Get("totp_code")}
	} else if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json request body")
		return
	}

	if s.factor != nil {
		s.factor.mu.Lock()
		defer s.factor.mu.Unlock()
		if allowed, _ := s.factor.attempts.Allow("login"); !allowed {
			writeError(w, 429, "too many failed login attempts")
			return
		}
	}
	failure := func() {
		s.limiter.RecordFailure(ip)
		if s.factor != nil {
			s.factor.attempts.RecordFailure("login")
		}
	}
	userMatch := subtle.ConstantTimeCompare([]byte(strings.TrimSpace(req.Username)), []byte(s.cfg.AdminUser)) == 1
	passOK, err := auth.VerifyPassword(req.Password, s.cfg.AdminPasswordHash)
	if err != nil {
		s.logger.Error("password hash verification failed", "error", err)
		writeError(w, http.StatusInternalServerError, "authentication configuration error")
		return
	}

	if !userMatch || !passOK {
		failure()
		writeError(w, http.StatusUnauthorized, "invalid username or password")
		return
	}

	f, err := s.currentFactor()
	if err != nil {
		writeError(w, 503, "authentication unavailable")
		return
	}
	totpEnabled := f.Secret != ""
	if totpEnabled {
		if strings.TrimSpace(req.TOTPCode) == "" {
			failure()
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error":         "totp code is required",
				"totp_required": true,
			})
			return
		}
		ok, err := s.consume(f, req.TOTPCode)
		if err != nil {
			writeError(w, 503, "authentication unavailable")
			return
		}
		if !ok {
			failure()
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error":         "invalid totp code",
				"totp_required": true,
			})
			return
		}
	}

	token, claims, err := s.sessions.SignEpoch(s.cfg.AdminUser, f.Epoch)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	s.limiter.Reset(ip)
	if s.factor != nil {
		s.factor.attempts.Reset("login")
	}
	s.sessions.SetCookie(w, r, token)
	if form {
		// Only a local relative URL can resume the original browser request.
		w.Header().Set("Location", path.Base(r.URL.Path)+"?"+r.URL.Query().Encode())
		w.WriteHeader(http.StatusSeeOther)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"username":      claims.Username,
		"totp_enabled":  totpEnabled,
		"expires_at":    time.Unix(claims.ExpiresAt, 0).UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := s.sessions.AuthenticateRequest(r); err == nil {
		if s.factor != nil {
			s.factor.mu.Lock()
			if p := s.factor.pending; p != nil && p.session == c.Nonce {
				s.factor.pending = nil
			}
			s.factor.mu.Unlock()
		}
		// Revoke server-side so a copy of this cookie stops working too,
		// including after a restart. A token that is already invalid has
		// nothing left to revoke.
		if s.store != nil {
			if err := db.RevokeSession(r.Context(), s.store.DB(), c.Nonce, time.Unix(c.ExpiresAt, 0)); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to revoke session")
				return
			}
		}
	}
	s.sessions.ClearCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	totpEnabled := s.totpRequired()
	claims, err := s.sessions.AuthenticateRequest(r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"authenticated": false,
			"error":         "unauthorized",
			"totp_required": totpEnabled,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"username":      claims.Username,
		"totp_enabled":  totpEnabled,
		"expires_at":    time.Unix(claims.ExpiresAt, 0).UTC().Format(time.RFC3339),
	})
}

// personalLogin keeps the authorization request in the browser. No client
// supplied return URL, provider login or script is needed.
func (s *Server) personalLogin(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/oauth/authorize", "/client-web/devices", "/client-web/send":
	default:
		return false
	}
	if _, err := s.sessions.AuthenticateRequest(r); err == nil {
		return false
	}
	if r.Method == "POST" && (r.URL.Path != "/client-web/send" || r.URL.Query().Has("draft_id")) {
		s.handleLogin(w, r)
		return true
	}
	if r.Method != "GET" || r.URL.Query().Has("pairing_ref") || !strings.Contains(r.Header.Get("Accept"), "text/html") {
		return false
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(`<!doctype html><meta charset=utf-8><title>信巢</title><a download href="../source.tar.gz">源码 / Source · AGPL-3.0-only</a><h1>信巢 · 个人内测</h1>
 <form method="post"><label>用户名 <input name="username" required></label>
 <label>密码 <input type="password" name="password" required></label>
 <label>动态码 <input name="totp_code" inputmode="numeric" required></label>
 <button>登录并继续核对</button></form>`))
	return true
}
