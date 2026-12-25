package httpapi

import (
	"crypto/subtle"
	"net/http"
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
	if err := decodeJSONBody(r, &req); err != nil {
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
			exp := time.Unix(c.ExpiresAt, 0)
			if err := db.RevokeSession(r.Context(), s.store.DB(), c.Nonce, exp); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to revoke session")
				return
			}
			if s.factor != nil {
				s.factor.recordRevoked(c.Nonce, exp)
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
