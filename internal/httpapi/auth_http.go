package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/db"
)

type apiWriter struct {
	http.ResponseWriter
	problem bool
}

func (w apiWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func wantsProblem(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept"), ",") {
		media, params, err := mime.ParseMediaType(part)
		if err != nil || media != "application/problem+json" {
			continue
		}
		if q, ok := params["q"]; ok {
			weight, e := strconv.ParseFloat(q, 64)
			if e != nil || !(weight > 0 && weight <= 1) {
				continue
			}
		}
		return true
	}
	return false
}

func errorBody(w http.ResponseWriter, status int, body map[string]any) {
	msg, _ := body["error"].(string)
	if body["code"] == nil {
		body["code"] = strings.ToLower(strings.ReplaceAll(http.StatusText(status), " ", "_"))
	}
	if body["message"] == nil {
		body["message"] = msg
	}
	if body["details"] == nil {
		body["details"] = map[string]any{}
	}
	w.Header().Add("Vary", "Accept")
	if a, ok := w.(apiWriter); ok && a.problem {
		w.Header().Set("Content-Type", "application/problem+json")
		code, _ := body["code"].(string)
		body["type"] = "urn:letterroost:error:" + code
		body["title"] = http.StatusText(status)
		body["status"] = status
		body["detail"] = body["message"]
		body["request_id"] = randomBase32()
	}
}

func failure(w http.ResponseWriter, status int, code, msg string) {
	body := map[string]any{"code": code, "error": code, "message": msg}
	switch code {
	case "reauth_required":
		body["details"] = map[string]int{"reauth_window_seconds": 600}
	case "totp_required", "totp_invalid":
		body["totp_required"] = true
		body["details"] = map[string]bool{"totp_required": true}
	case "session_expired", "session_required":
		body["authenticated"] = false
		if code == "session_expired" {
			body["details"] = map[string]string{"reason": "expired"}
		}
	}
	writeJSON(w, status, body)
}

func expired(w http.ResponseWriter) { failure(w, 401, "session_expired", "unauthorized") }

func unavailable(w http.ResponseWriter) {
	failure(w, 503, "auth_unavailable", "authentication unavailable")
}

func strictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		writeError(w, 400, "invalid json request body")
		return false
	}
	return true
}

func (s *Server) audit(r *http.Request, c *session, event, code string) {
	actor, id, sid, outcome := "anonymous", "", "", "ok"
	if c != nil {
		actor, id, sid = c.kind, c.Username, c.Nonce
		if actor == "mobile" {
			actor = "native"
		}
	}
	switch code {
	case "rate_limited":
		outcome = "locked"
	case "invalid_credentials", "totp_invalid":
		outcome = "invalid"
	case "":
	default:
		outcome = "denied"
	}
	_, err := s.store.DB().Exec(`INSERT INTO auth_audit_logs(id,occurred_at,actor_kind,actor_id,session_id,event,outcome,error_code,ip) VALUES(?,?,?,?,?,?,?,?,?)`, randomBase32(), db.FormatTime(s.now()), actor, id, sid, event, outcome, code, auth.ClientIPFrom(r, s.cfg.TrustedProxies...))
	if err != nil {
		s.logger.Error("security audit write failed", "event", event)
	}
}

func (s *Server) interactive(w http.ResponseWriter, r *http.Request, csrf func(*http.Request) bool) {
	p := r.URL.Path

	if strings.HasPrefix(p, "/api/auth/") || strings.HasPrefix(p, "/api/mobile/auth/") || strings.HasPrefix(p, "/api/mcp/tokens") {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	native := strings.HasPrefix(p, "/api/mobile/auth/")
	hasAuth := len(r.Header.Values("Authorization")) > 0
	if hasAuth || native {
		if len(r.Header.Values("Sec-Fetch-Site")) > 1 || s.mobileOrigin(w, r) == "" {
			failure(w, 403, "cross_site_request", "invalid mobile request")
			return
		}
		cookieOnly := p == "/api/auth/security" || p == "/api/mobile/authorize" || p == "/api/mobile/exchange"
		login := p == "/api/auth/login" || p == "/api/mobile/auth/login"
		if hasAuth && (!strings.HasPrefix(bearer(r), "lr_app_") || !strings.HasPrefix(p, "/api/") || cookieOnly || login) {
			expired(w)
			return
		}
		if native && !hasAuth && p != "/api/mobile/auth/login" {
			expired(w)
			return
		}
		if p == "/api/mobile/auth/login" {
			media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if media != "application/json" {
				writeError(w, 400, "expected JSON body")
				return
			}
		}
		s.mux.ServeHTTP(w, r)
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" && r.Method != "OPTIONS" {
		site := r.Header.Get("Sec-Fetch-Site")
		requireOrigin := p == "/api/messages/batch-flags" || strings.HasPrefix(p, "/api/auth/") && p != "/api/auth/login" && p != "/api/auth/logout"
		if !csrf(r) || (site != "" && site != "same-origin") || len(r.Header.Values("Sec-Fetch-Site")) > 1 ||
			len(r.Header.Values("Origin")) > 1 || (requireOrigin && r.Header.Get("Origin") == "") {
			failure(w, 403, "cross_site_request", "csrf validation failed")
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		write := r.Method != "GET" && r.Method != "HEAD"
		if write {
			// Give revocations a linearization point with respect to in-flight writes.
			if strings.HasPrefix(p, "/api/auth/") || strings.HasPrefix(p, "/api/mobile/auth/") {
				s.writes.Lock()
				defer s.writes.Unlock()
			} else {
				s.writes.RLock()
				defer s.writes.RUnlock()
			}
		}
		c, err := s.authenticate(r)
		if err != nil {
			switch {
			case errors.Is(err, auth.ErrSessionMissing):
				failure(w, 401, "session_required", "unauthorized")
			case errors.Is(err, auth.ErrSessionInvalid), errors.Is(err, auth.ErrSessionExpired):
				expired(w)
			default:
				unavailable(w)
			}
			return
		}
		sensitive := (strings.HasPrefix(p, "/api/accounts") && r.Pattern != "POST /api/accounts/{id}/sync") ||
			strings.HasPrefix(p, "/api/webhooks") ||
			strings.HasPrefix(p, "/api/mcp/tokens") ||
			strings.HasPrefix(p, "/api/auth/totp/") ||
			(strings.HasPrefix(p, "/api/auth/sessions/") && r.PathValue("id") != c.Nonce)
		if write && sensitive && c.reauth == nil {
			s.audit(r, c, "config_write", "reauth_required")
			failure(w, 403, "reauth_required", "password verification required")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, c)))
	})
}
