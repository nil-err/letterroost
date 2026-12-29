package httpapi

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/db"
)

const iosMobileCallback = "letterroost-ios://oauth/callback"

// Only the ordinary Web server issues these transient grants. A restart
// invalidates outstanding codes. Never store browser cookies or verifiers.
type mobileCodes struct {
	sync.Mutex
	pending map[string]mobileGrant
}

type mobileGrant struct {
	origin    string
	claims    auth.SessionClaims
	challenge [sha256.Size]byte
	expires   time.Time
}

func (m *mobileCodes) issue(g mobileGrant, now time.Time) string {
	m.Lock()
	defer m.Unlock()
	if m.pending == nil {
		m.pending = make(map[string]mobileGrant)
	}
	for code, old := range m.pending {
		if !now.Before(old.expires) {
			delete(m.pending, code)
		}
	}
	if len(m.pending) >= 1024 {
		return ""
	}
	var b [32]byte
	rand.Read(b[:])
	code := base64.RawURLEncoding.EncodeToString(b[:])
	m.pending[code] = g
	return code
}

func (m *mobileCodes) redeem(code, verifier, origin string, now time.Time) (auth.SessionClaims, bool) {
	m.Lock()
	defer m.Unlock()
	g, ok := m.pending[code]
	if !ok || !now.Before(g.expires) || g.origin != origin || g.challenge != sha256.Sum256([]byte(verifier)) {
		return auth.SessionClaims{}, false
	}
	delete(m.pending, code)
	return g.claims, true
}

// The trusted proxy must overwrite forwarded headers. Bind each grant to
// one public origin even when the same server accepts multiple Web hosts.
func (s *Server) mobileOrigin(w http.ResponseWriter, r *http.Request) string {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
	u, err := validateHTTPURL(s.effectiveRequestOrigin(r))
	if err != nil || u.RequestURI() != "/" || u.Fragment != "" {
		return ""
	}
	origin := canonicalOrigin(u)
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "none", "same-origin":
	default:
		return ""
	}
	for _, key := range []string{"Origin", "Referer"} {
		for _, raw := range r.Header.Values(key) {
			ref, err := validateHTTPURL(raw)
			if err != nil || canonicalOrigin(ref) != origin {
				return ""
			}
		}
	}
	return origin
}

var (
	mobileState    = regexp.MustCompile(`^[A-Za-z0-9._~-]{16,256}$`)
	mobileVerifier = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
)

func (s *Server) mobileAuthorize(w http.ResponseWriter, r *http.Request) {
	origin := s.mobileOrigin(w, r)
	if origin == "" || r.Method != http.MethodGet {
		writeError(w, 403, "invalid mobile request")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	challenge := q.Get("code_challenge")
	digest, decodeErr := base64.RawURLEncoding.Strict().DecodeString(challenge)
	if err != nil || len(q["state"]) != 1 || len(q["code_challenge"]) != 1 ||
		!mobileState.MatchString(q.Get("state")) || len(challenge) != 43 ||
		decodeErr != nil || len(digest) != sha256.Size {
		writeError(w, 400, "invalid mobile authorization")
		return
	}
	claims, err := s.authenticate(r)
	if err != nil {
		s.mobileLogin(w)
		return
	}
	now := s.now()
	expires := now.Add(time.Minute)
	if end := time.Unix(claims.ExpiresAt, 0); end.Before(expires) {
		expires = end
	}
	code := s.mobile.issue(mobileGrant{origin: origin, claims: claims.SessionClaims, challenge: [sha256.Size]byte(digest), expires: expires}, now)
	if code == "" {
		writeError(w, 503, "too many pending authorizations")
		return
	}
	w.Header().Set("Location", iosMobileCallback+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode())
	w.WriteHeader(http.StatusFound)
}

// Use the existing Web login component and /api/auth/login. The relative
// base preserves any prefix stripped by the proxy. Reload after login to
// resume the same request without accepting a caller-supplied return URL.
func (s *Server) mobileLogin(w http.ResponseWriter) {
	var index []byte
	if s.cfg.StaticFS != nil {
		index, _ = fs.ReadFile(s.cfg.StaticFS, "index.html")
	}
	if !bytes.Contains(index, []byte("<head>")) {
		writeError(w, 503, "Web login unavailable")
		return
	}
	head := `<head><base href="../../" data-mobile-login>`
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Write(bytes.Replace(index, []byte("<head>"), []byte(head), 1))
}

func (s *Server) mobileExchange(w http.ResponseWriter, r *http.Request) {
	origin := s.mobileOrigin(w, r)
	if origin == "" {
		writeError(w, 403, "invalid mobile request")
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || r.URL.RawQuery != "" {
		writeError(w, 400, "expected JSON body")
		return
	}
	var req struct {
		Code     string `json:"code"`
		Verifier string `json:"code_verifier"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || !mobileVerifier.MatchString(req.Verifier) {
		writeError(w, 400, "invalid mobile exchange")
		return
	}
	claims, ok := s.mobile.redeem(req.Code, req.Verifier, origin, s.now())
	if !ok {
		writeError(w, 400, "invalid or expired code")
		return
	}
	s.writes.RLock()
	defer s.writes.RUnlock()
	parent := &session{SessionClaims: claims, legacy: !strings.HasPrefix(claims.Nonce, "ses_")}
	child := &session{kind: "web", platform: "ios", label: "LetterRoost iOS (Legacy)"}
	child.Epoch = claims.Epoch
	var raw string
	if err := s.store.WithTx(r.Context(), func(tx *sql.Tx) error {
		if e := s.live(tx, parent); e != nil {
			return e
		}
		child.absolute = time.Unix(parent.ExpiresAt, 0).UTC()
		if !parent.legacy {
			var end string
			if e := tx.QueryRow("SELECT absolute_expires_at FROM sessions WHERE id=?", parent.Nonce).Scan(&end); e != nil {
				return e
			}
			var e error
			child.absolute, e = db.ParseTime(end)
			if e != nil {
				return e
			}
		}
		var e error
		raw, e = s.issue(r, tx, child)
		return e
	}); err != nil {
		writeError(w, 400, "invalid or expired code")
		return
	}
	s.sessions.SetCookieUntil(w, r, raw, child.absolute)
	s.audit(r, child, "login", "")
	writeJSON(w, 200, map[string]bool{"authenticated": true})
}
