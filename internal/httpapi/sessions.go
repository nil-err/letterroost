package httpapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mcp"
)

const day = 24 * time.Hour
const reauthWindow = 10 * time.Minute

type session struct {
	auth.SessionClaims
	kind, platform, label string
	absolute              time.Time
	reauth                *time.Time
	legacy                bool
}
type sessionKey struct{}

func current(r *http.Request) *session { v, _ := r.Context().Value(sessionKey{}).(*session); return v }

func bearer(r *http.Request) string {
	parts := strings.Fields(r.Header.Get("Authorization"))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	return parts[1]
}

func newToken(kind string) string {
	var b [32]byte
	rand.Read(b[:])
	prefix := "lr_web_"
	if kind == "mobile" {
		prefix = "lr_app_"
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b[:])
}

func expiry(now, absolute time.Time, kind string) time.Time {
	idle := 7 * day
	if kind == "mobile" {
		idle = 30 * day
	}
	if sliding := now.Add(idle); sliding.Before(absolute) {
		return sliding
	}
	return absolute
}

func (s *Server) issue(r *http.Request, tx *sql.Tx, c *session) (string, error) {
	now := s.now().UTC()
	c.Nonce = "ses_" + randomBase32()
	c.Username = s.cfg.AdminUser
	raw := newToken(c.kind)
	if c.absolute.IsZero() {
		ttl := 14 * day
		if c.kind == "mobile" {
			ttl = 90 * day
		}
		c.absolute = now.Add(ttl)
	}
	end := expiry(now, c.absolute, c.kind)
	c.ExpiresAt = end.Unix()
	var reauthed any
	if c.reauth != nil {
		reauthed = db.FormatTime(c.reauth.Add(-reauthWindow))
	}
	stamp := db.FormatTime(now)
	_, err := tx.ExecContext(r.Context(), `INSERT INTO sessions(id,session_kind,token_hash,token_prefix,username,epoch,platform,device_label,created_ip,user_agent,created_at,last_seen_at,expires_at,absolute_expires_at,reauthed_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, c.Nonce, c.kind, mcp.HashToken(raw), raw[:15], c.Username, c.Epoch, c.platform, c.label, auth.ClientIPFrom(r, s.cfg.TrustedProxies...), shortUA(r), stamp, stamp, db.FormatTime(end), db.FormatTime(c.absolute), reauthed)
	return raw, err
}

func shortUA(r *http.Request) string {
	ua := r.UserAgent()
	if len(ua) > 256 {
		ua = ua[:256]
	}
	return ua
}

func (s *Server) authenticate(r *http.Request) (*session, error) {
	kind := "web"
	interval := 15 * time.Minute
	var raw string
	if len(r.Header.Values("Authorization")) > 0 {
		raw = bearer(r)
		if !strings.HasPrefix(raw, "lr_app_") {
			return nil, auth.ErrSessionInvalid
		}
		kind = "mobile"
		interval = 6 * time.Hour
	} else {
		cookie, err := r.Cookie(s.sessions.CookieName())
		if err != nil {
			return nil, auth.ErrSessionMissing
		}
		raw = cookie.Value
		if !strings.HasPrefix(raw, "lr_web_") {
			claims, err := s.sessions.Verify(raw)
			if err != nil {
				return nil, err
			}
			return &session{SessionClaims: *claims, legacy: true, kind: "web", platform: "web", absolute: time.Unix(claims.ExpiresAt, 0).UTC()}, nil
		}
	}
	if len(raw) != 50 {
		return nil, auth.ErrSessionInvalid
	}
	f, err := s.factor.read()
	if err != nil {
		return nil, err
	}
	c := &session{kind: kind}
	c.Username = s.cfg.AdminUser
	c.Epoch = f.Epoch
	now := s.now().UTC()
	stamp := db.FormatTime(now)
	var seen, end, absolute, reauthed string
	hash := mcp.HashToken(raw)
	err = s.store.DB().QueryRowContext(r.Context(), `SELECT id,platform,device_label,coalesce(last_seen_at,''),expires_at,absolute_expires_at,coalesce(reauthed_at,'') FROM sessions
 WHERE token_hash=? AND session_kind=? AND username=? AND epoch=? AND revoked_at IS NULL`, hash, kind, c.Username, c.Epoch).Scan(&c.Nonce, &c.platform, &c.label, &seen, &end, &absolute, &reauthed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, auth.ErrSessionExpired
	}
	if err != nil {
		return nil, err
	}
	expires, _ := db.ParseTime(end)
	c.absolute, _ = db.ParseTime(absolute)
	if !now.Before(expires) || !now.Before(c.absolute) {
		return nil, auth.ErrSessionExpired
	}
	if t, e := db.ParseTime(reauthed); e == nil && !now.Before(t) && now.Sub(t) < reauthWindow {
		until := t.Add(reauthWindow)
		c.reauth = &until
	}
	last, _ := db.ParseTime(seen)
	if now.Sub(last) >= interval {
		expires = expiry(now, c.absolute, kind)
		_, err = s.store.DB().ExecContext(r.Context(), `UPDATE sessions SET last_seen_at=?,expires_at=? WHERE token_hash=? AND revoked_at IS NULL AND coalesce(last_seen_at,'')=? AND epoch=?`, stamp, db.FormatTime(expires), hash, seen, c.Epoch)
		if err != nil {
			return nil, err
		}
	}
	c.ExpiresAt = expires.Unix()
	return c, nil
}

// Check the authorizing session again in the transaction that consumes a grant or changes credentials.
func (s *Server) live(tx *sql.Tx, c *session) error {
	f, err := s.factor.readFrom(tx)
	if err != nil {
		return err
	}
	if f.Epoch != c.Epoch || c.Username != s.cfg.AdminUser || s.now().Unix() >= c.ExpiresAt {
		return auth.ErrSessionExpired
	}
	if c.legacy {
		revoked, err := db.IsSessionRevoked(context.Background(), tx, c.Nonce)
		if err != nil {
			return err
		}
		if revoked {
			return auth.ErrSessionExpired
		}
		return nil
	}
	var ok bool
	now := db.FormatTime(s.now())
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND username=? AND epoch=? AND revoked_at IS NULL AND expires_at>? AND absolute_expires_at>?)`, c.Nonce, c.Username, c.Epoch, now, now).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return auth.ErrSessionExpired
	}
	return nil
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	c := current(r)
	now := db.FormatTime(s.now())
	rows, err := s.store.DB().QueryContext(r.Context(), `SELECT id,session_kind,platform,device_label,created_at,last_seen_at,expires_at,absolute_expires_at FROM sessions WHERE username=? AND epoch=? AND revoked_at IS NULL AND expires_at>? AND absolute_expires_at>? ORDER BY created_at DESC`, c.Username, c.Epoch, now, now)
	if err != nil {
		unavailable(w)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, kind, platform, label, created, end, absolute string
		var seen *string
		if rows.Scan(&id, &kind, &platform, &label, &created, &seen, &end, &absolute) != nil {
			unavailable(w)
			return
		}
		items = append(items, map[string]any{"id": id, "session_kind": kind, "platform": platform, "device_label": label, "created_at": created, "last_seen_at": seen, "expires_at": end, "absolute_expires_at": absolute, "is_current": id == c.Nonce})
	}
	if rows.Err() != nil {
		unavailable(w)
		return
	}
	writeJSON(w, 200, map[string]any{"sessions": items})
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	c := current(r)
	raw := newToken("mobile")
	now := s.now().UTC()
	end := expiry(now, c.absolute, c.kind)
	// Keep the stable device ID so a simultaneous kick also covers the rotated token.
	stamp := db.FormatTime(now)
	res, err := s.store.DB().ExecContext(r.Context(), `
 UPDATE sessions SET token_hash=?,token_prefix=?,last_seen_at=?,expires_at=?
 WHERE id=? AND token_hash=? AND session_kind='mobile' AND revoked_at IS NULL
 AND expires_at>? AND absolute_expires_at>? AND epoch=? AND username=?`,
		mcp.HashToken(raw), raw[:15], stamp, db.FormatTime(end), c.Nonce, mcp.HashToken(bearer(r)),
		stamp, stamp, c.Epoch, c.Username)
	if err != nil {
		unavailable(w)
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		expired(w)
		return
	}
	c.ExpiresAt = end.Unix()
	s.audit(r, c, "refresh", "")
	s.profile(w, r, c, raw, false)
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	c := current(r)
	id := r.PathValue("id")
	if id == c.Nonce {
		s.logout(w, r, c)
		return
	}
	res, err := s.store.DB().ExecContext(r.Context(), "UPDATE sessions SET revoked_at=? WHERE id=? AND username=? AND revoked_at IS NULL", db.FormatTime(s.now()), id, c.Username)
	if err != nil {
		unavailable(w)
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		writeError(w, 404, "session not found")
		return
	}
	s.audit(r, c, "session_revoke", "")
	writeJSON(w, 200, map[string]bool{"revoked": true})
}

func (s *Server) handleRevokeAll(w http.ResponseWriter, r *http.Request) {
	c := current(r)
	err := s.changeFactor(r, c, "", func(f *factorState, tx *sql.Tx) error { return nil })
	if err != nil {
		unavailable(w)
		return
	}
	if c.kind == "web" {
		s.sessions.ClearCookie(w, r)
	}
	s.audit(r, c, "session_revoke_all", "")
	writeJSON(w, 200, map[string]bool{"revoked": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.writes.Lock()
	defer s.writes.Unlock()
	c, err := s.authenticate(r)
	if err != nil && !errors.Is(err, auth.ErrSessionInvalid) && !errors.Is(err, auth.ErrSessionExpired) && !errors.Is(err, auth.ErrSessionMissing) {
		unavailable(w)
		return
	}
	s.logout(w, r, c)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, c *session) {
	if c != nil {
		var err error
		if c.legacy {
			err = db.RevokeSession(r.Context(), s.store.DB(), c.Nonce, c.absolute)
			if err == nil {
				s.factor.recordRevoked(c.Nonce, c.absolute)
			}
		} else {
			_, err = s.store.DB().ExecContext(r.Context(), "UPDATE sessions SET revoked_at=? WHERE id=? AND username=?", db.FormatTime(s.now()), c.Nonce, c.Username)
		}
		if err != nil {
			unavailable(w)
			return
		}
		s.audit(r, c, "logout", "")
	}
	if len(r.Header.Values("Authorization")) == 0 {
		s.sessions.ClearCookie(w, r)
	}
	writeJSON(w, 200, map[string]bool{"ok": true, "revoked": true})
}
