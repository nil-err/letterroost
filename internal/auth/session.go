package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

const (
	DefaultSessionCookieName = "mailhub_session"
	DefaultSessionTTL        = 7 * 24 * time.Hour
)

var (
	ErrSessionMissing = errors.New("session cookie missing")
	ErrSessionInvalid = errors.New("session token invalid")
	ErrSessionExpired = errors.New("session token expired")
)

// SessionClaims holds signed single-user session metadata.
type SessionClaims struct {
	Username  string `json:"u"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
	Epoch     string `json:"epoch,omitempty"`
	Nonce     string `json:"jti"`
}

// SessionManager issues and verifies HMAC-SHA256 signed session cookies.
type SessionManager struct {
	validate       func(*SessionClaims) bool
	secret         []byte
	cookieName     string
	ttl            time.Duration
	forceSecure    bool
	trustedProxies []netip.Prefix
	now            func() time.Time
}

// SessionOption customizes a SessionManager.
type SessionOption func(*SessionManager)

func WithCookieName(name string) SessionOption {
	return func(m *SessionManager) {
		if strings.TrimSpace(name) != "" {
			m.cookieName = name
		}
	}
}

func WithSessionTTL(ttl time.Duration) SessionOption {
	return func(m *SessionManager) {
		if ttl > 0 {
			m.ttl = ttl
		}
	}
}

func WithForceSecureCookie(force bool) SessionOption {
	return func(m *SessionManager) { m.forceSecure = force }
}

func WithTrustedProxies(prefixes []netip.Prefix) SessionOption {
	return func(m *SessionManager) {
		if len(prefixes) > 0 {
			m.trustedProxies = append([]netip.Prefix(nil), prefixes...)
		}
	}
}

func WithSessionClock(fn func() time.Time) SessionOption {
	return func(m *SessionManager) {
		if fn != nil {
			m.now = fn
		}
	}
}

// NewSessionManager constructs an HMAC-SHA256 session manager.
func NewSessionManager(secret []byte, opts ...SessionOption) (*SessionManager, error) {
	if len(secret) < 16 {
		return nil, errors.New("session secret must be at least 16 bytes")
	}
	secCopy := make([]byte, len(secret))
	copy(secCopy, secret)
	m := &SessionManager{
		secret:     secCopy,
		cookieName: DefaultSessionCookieName,
		ttl:        DefaultSessionTTL,
		now:        func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		opt(m)
	}
	return m, nil
}

// CookieName returns the configured session cookie name.
func (m *SessionManager) CookieName() string {
	return m.cookieName
}

// Sign creates a signed session token for username.
func (m *SessionManager) Sign(username string) (string, *SessionClaims, error) {
	return m.SignEpoch(username, "")
}

// WithValidation scopes a copy to the current Web authenticator.
func (m *SessionManager) WithValidation(validate func(*SessionClaims) bool) *SessionManager {
	copy := *m
	copy.validate = validate
	return &copy
}

func (m *SessionManager) SignEpoch(username, epoch string) (string, *SessionClaims, error) {
	if strings.TrimSpace(username) == "" {
		return "", nil, errors.New("username must not be empty")
	}
	nonceBytes := make([]byte, 12)
	if _, err := rand.Read(nonceBytes); err != nil {
		return "", nil, fmt.Errorf("generate session nonce: %w", err)
	}
	now := m.now().UTC()
	claims := &SessionClaims{
		Username: username, Epoch: epoch,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(m.ttl).Unix(),
		Nonce:     hex.EncodeToString(nonceBytes),
	}
	return m.signClaims(claims)
}

// ReissueCookie gives an authenticated session an independent nonce without
// extending its lifetime or dropping any authentication restrictions.
func (m *SessionManager) ReissueCookie(w http.ResponseWriter, r *http.Request, parent SessionClaims) error {
	var nonce [12]byte
	rand.Read(nonce[:])
	parent.Nonce = hex.EncodeToString(nonce[:])
	token, _, err := m.signClaims(&parent)
	if err != nil {
		return err
	}
	if _, err := m.Verify(token); err != nil {
		return err
	}
	remaining := parent.ExpiresAt - m.now().Unix()
	if remaining <= 0 {
		return ErrSessionExpired
	}
	m.setCookie(w, r, token, int(remaining))
	return nil
}

func (m *SessionManager) signClaims(claims *SessionClaims) (string, *SessionClaims, error) {
	payloadRaw, err := json.Marshal(claims)
	if err != nil {
		return "", nil, fmt.Errorf("marshal claims: %w", err)
	}
	payloadEnc := base64.RawURLEncoding.EncodeToString(payloadRaw)
	sig := m.computeMAC(payloadEnc)
	token := payloadEnc + "." + base64.RawURLEncoding.EncodeToString(sig)
	return token, claims, nil
}

// Verify validates signature and expiration of a session token.
func (m *SessionManager) Verify(token string) (*SessionClaims, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, ErrSessionInvalid
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrSessionInvalid
	}
	expected := m.computeMAC(parts[0])
	if !hmac.Equal(sig, expected) {
		return nil, ErrSessionInvalid
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, ErrSessionInvalid
	}
	var claims SessionClaims
	if err := json.Unmarshal(payloadRaw, &claims); err != nil {
		return nil, ErrSessionInvalid
	}
	if claims.Username == "" || claims.ExpiresAt <= 0 {
		return nil, ErrSessionInvalid
	}
	if m.now().UTC().Unix() >= claims.ExpiresAt {
		return nil, ErrSessionExpired
	}
	if m.validate != nil && !m.validate(&claims) {
		return nil, ErrSessionInvalid
	}
	return &claims, nil
}

// SetCookie writes the signed session cookie with HttpOnly, SameSite=Lax, and automatic Secure detection.
func (m *SessionManager) SetCookie(w http.ResponseWriter, r *http.Request, token string) {
	if strings.HasPrefix(token, "lr_web_") {
		m.setCookie(w, r, token, 14*86400)
		return
	}
	m.setCookie(w, r, token, int(m.ttl.Seconds()))
}

// SetCookieUntil caps a reissued cookie at its original absolute deadline.
func (m *SessionManager) SetCookieUntil(w http.ResponseWriter, r *http.Request, token string, deadline time.Time) {
	m.setCookie(w, r, token, max(1, int(deadline.Unix()-m.now().Unix())))
}

func (m *SessionManager) setCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     m.cookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   IsHTTPSRequestFrom(r, m.trustedProxies...) || m.forceSecure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	})
}

// ClearCookie expires the session cookie immediately.
func (m *SessionManager) ClearCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     m.cookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   IsHTTPSRequestFrom(r, m.trustedProxies...) || m.forceSecure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
	})
}

// AuthenticateRequest extracts and validates the session cookie from r.
func (m *SessionManager) AuthenticateRequest(r *http.Request) (*SessionClaims, error) {
	c, err := r.Cookie(m.cookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return nil, ErrSessionMissing
	}
	return m.Verify(c.Value)
}

func (m *SessionManager) computeMAC(payloadEnc string) []byte {
	mac := hmac.New(sha256.New, m.secret)
	mac.Write([]byte("mailhub.session.v1."))
	mac.Write([]byte(payloadEnc))
	return mac.Sum(nil)
}

// IsHTTPSRequest reports whether r arrived over direct TLS or via a trusted loopback HTTPS reverse proxy.
func IsHTTPSRequest(r *http.Request) bool {
	return IsHTTPSRequestFrom(r)
}

// IsHTTPSRequestFrom reports whether r arrived over direct TLS or via a trusted HTTPS reverse proxy.
// X-Forwarded-Proto is honored only when r.RemoteAddr is loopback or listed in trusted.
func IsHTTPSRequestFrom(r *http.Request, trusted ...netip.Prefix) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if !IsTrustedProxy(r, trusted...) {
		return false
	}
	xfp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if xfp != "" {
		first := strings.TrimSpace(strings.Split(xfp, ",")[0])
		if strings.EqualFold(first, "https") {
			return true
		}
	}
	return false
}
