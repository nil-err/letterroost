// Package clientapi implements LetterRoost v1 for isolated instances.
// The synthetic lab has no upstream transport.
package clientapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/storage"
)

type J = map[string]any

const maxFile = 10 << 20

var scopes = []string{"mail.read", "mail.attachments", "mail.modify", "mail.organize", "mail.draft", "mail.send"}
var validID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,256}$`)

func random(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(h[:])
}
func valid32(s string) bool {
	b, e := base64.RawURLEncoding.Strict().DecodeString(s)
	return len(s) == 43 && e == nil && len(b) == 32
}
func respond(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status != 204 {
		json.NewEncoder(w).Encode(data)
	}
}
func fail(w http.ResponseWriter, status int) {
	code := map[int]string{400: "bad_request", 401: "unauthorized", 403: "forbidden", 404: "not_found", 409: "conflict", 410: "cursor_expired", 412: "version_conflict", 413: "too_large", 500: "internal_error"}[status]
	respond(w, status, J{"error": J{"code": code, "retryable": status >= 500, "request_id": random(16)}})
}

type Config struct {
	Instance, ClientID, ClientName, RedirectURI string
	Personal                                    *Personal
	Accounts                                    []string
	UnknownDelivery                             bool
}
type grant struct {
	ID, Account string
	Scopes      []string
}

func (g *grant) can(scope string) bool { return slices.Contains(g.Scopes, scope) }

type request struct {
	Session, Challenge, State, Account, Callback string
	Scopes                                       []string
	Until                                        time.Time
	Paired                                       bool
}
type Server struct {
	cfg                      Config
	archive                  *archive.Engine
	db                       *sql.DB
	files                    *storage.Manager
	sessions                 *auth.SessionManager
	now                      func() time.Time
	mu                       sync.Mutex
	pending, codes           map[string]*request
	approvals                map[string]time.Time
	registration, proofNonce string
	pages                    map[string]cursor
}

func New(store *db.Store, files *storage.Manager, sessions *auth.SessionManager, now func() time.Time, c Config) (*Server, error) {
	u, e := url.Parse(c.RedirectURI)
	if c.Personal != nil && !c.Personal.valid(c) {
		return nil, errors.New("invalid personal registration")
	}
	if e != nil || (c.Personal == nil && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(c.RedirectURI, "?#*\\") || !validID.MatchString(c.ClientID) || c.ClientName == "" || c.Instance == "" || len(c.Accounts) == 0 {
		return nil, errors.New("invalid client registration")
	}
	conn := store.DB()
	tx, e := conn.Begin()
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	if _, e = tx.Exec(schema); e != nil {
		return nil, e
	}
	if c.Personal != nil {
		if _, e = tx.Exec("CREATE TABLE IF NOT EXISTS personal_view(id TEXT PRIMARY KEY,hash TEXT NOT NULL)"); e != nil {
			return nil, e
		}
		if c.Personal.Send == nil {
			if _, e = tx.Exec("DELETE FROM client_grants WHERE scopes <> 'mail.read'"); e != nil {
				return nil, e
			}
		}
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	return &Server{archive: archive.NewEngine(store, files), approvals: map[string]time.Time{}, cfg: c, db: conn, files: files, sessions: sessions, now: now, pending: map[string]*request{}, codes: map[string]*request{}, registration: digest(c.Instance + "\x00" + c.ClientID + "\x00" + c.RedirectURI), proofNonce: random(32), pages: map[string]cursor{}}, nil
}
func Matches(p string) bool {
	return p == "/.well-known/mailhub" || p == "/oauth/authorize" || p == "/oauth/token" || p == "/oauth/revoke" || strings.HasPrefix(p, "/client-web/") || strings.HasPrefix(p, "/api/v1/")
}
func unique(v url.Values) bool {
	for _, a := range v {
		if len(a) != 1 {
			return false
		}
	}
	return true
}
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	if r.Method == "GET" && r.URL.Path == "/.well-known/mailhub" {
		caps := []string{"sync", "raw", "drafts", "send", "pairing"}
		if p := s.cfg.Personal; p != nil {
			caps = []string{"sync", "pairing"}
			if p.Send != nil {
				caps = append(caps, "drafts", "send")
			}
		}
		respond(w, 200, J{"versions": []string{"v1"}, "api": "api/v1/", "authorize": "oauth/authorize", "token": "oauth/token", "revoke": "oauth/revoke", "capabilities": caps, "max_attachment_bytes": maxFile})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFile+65536)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, 413)
		return
	}
	// One lock orders consent, rotation, revocation and transaction commit on this single instance.
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, m := range []map[string]*request{s.pending, s.codes} {
		for k, v := range m {
			if !now.Before(v.Until) {
				delete(m, k)
			}
		}
	}
	for k, until := range s.approvals {
		if !now.Before(until) {
			delete(s.approvals, k)
		}
	}
	for k, c := range s.pages {
		if !now.Before(c.until) {
			delete(s.pages, k)
		}
	}
	if err := s.expire(now.UnixNano()); err != nil {
		fail(w, 500)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if strings.HasPrefix(r.URL.Path, "/api/v1/") {
		if err != nil || !unique(q) {
			fail(w, 400)
			return
		}
		s.api(w, r, body)
		return
	}
	bad := func() { respond(w, 400, J{"error": "invalid_request"}) }
	if err != nil || !unique(q) {
		bad()
		return
	}
	if r.Method == "POST" {
		ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if ct != "application/x-www-form-urlencoded" || len(body) > 16384 || len(q) > 0 {
			bad()
			return
		}
		q, err = url.ParseQuery(string(body))
		if err != nil {
			bad()
			return
		}
		if r.URL.Path == "/oauth/token" || r.URL.Path == "/oauth/revoke" {
			if !unique(q) {
				bad()
				return
			}
			s.token(w, r.URL.Path, q)
			return
		}
		if r.Header.Get("Origin") == "" || !auth.CheckCSRF(r, nil) {
			fail(w, 403)
			return
		}
	} else if r.Method != "GET" {
		bad()
		return
	}
	session := ""
	if claims, e := s.sessions.AuthenticateRequest(r); e == nil {
		session = claims.Nonce
	}
	if r.URL.Path == "/oauth/authorize" && r.Method == "GET" {
		ref := q.Get("pairing_ref")
		p := &request{Until: now.Add(5 * time.Minute), Session: session}
		if q.Has("pairing_ref") {
			p = s.pending[ref]
			delete(s.pending, ref)
			if p == nil || !p.Paired || p.State != "" {
				bad()
				return
			}
		}
		if q.Get("client_id") != s.cfg.ClientID || q.Get("redirect_uri") != s.cfg.RedirectURI || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || !validID.MatchString(q.Get("state")) || s.cfg.Personal != nil && !valid32(q.Get("state")) || !valid32(q.Get("code_challenge")) {
			bad()
			return
		}
		if p.Session == "" {
			fail(w, 401)
			return
		}
		p.State = q.Get("state")
		p.Challenge = q.Get("code_challenge")
		p.Scopes = strings.Split(q.Get("scope"), " ")
		for _, scope := range p.Scopes {
			if !slices.Contains(scopes, scope) || s.cfg.Personal != nil && !s.cfg.Personal.permits(scope) {
				respond(w, 400, J{"error": "invalid_scope"})
				return
			}
		}
		id := random(24)
		s.pending[id] = p
		if p.Paired {
			// The phone gets a continuation only. Web approval requires the original cookie.
			info := J{"continue": id, "compare": p.Challenge[:10], "client": s.cfg.ClientName, "instance": s.cfg.Instance, "scopes": p.Scopes, "account_id": p.Account}
			if browser(r) {
				render(w, phonePage, info)
			} else {
				respond(w, 200, info)
			}
			return
		}
		s.review(w, id, p)
		return
	}
	if r.URL.Path == "/client-web/continue" && r.Method == "GET" {
		id := q.Get("id")
		p := s.pending[id]
		if p == nil || !p.Paired || p.State == "" {
			bad()
			return
		}
		if p.Callback == "" {
			if browser(r) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(202)
				io.WriteString(w, "请在 Web 确认后刷新 / Refresh after Web approval")
				return
			}
			respond(w, 202, J{"pending": true})
			return
		}
		delete(s.pending, id)
		redirect(w, p.Callback)
		return
	}
	if session == "" {
		fail(w, 401)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /client-web/pair":
		a := q.Get("account_id")
		if !s.allowed(a) {
			fail(w, 403)
			return
		}
		ref := random(16)
		s.pending[ref] = &request{Session: session, Paired: true, Account: a, Until: now.Add(120 * time.Second)}
		if browser(r) {
			showCode(w, ref)
			return
		}
		respond(w, 201, J{"pairing_ref": ref, "expires_in": 120})
	case "GET /client-web/devices":
		items, err := s.deviceList()
		if err != nil {
			fail(w, 500)
			return
		}
		pending := []string{}
		for k, p := range s.pending {
			if p.Session == session && p.Paired && p.State != "" && p.Callback == "" {
				pending = append(pending, k)
			}
		}
		if browser(r) {
			accounts := []string{}
			for _, a := range s.cfg.Accounts {
				if s.allowed(a) {
					accounts = append(accounts, a)
				}
			}
			render(w, devicesPage, J{"instance": s.cfg.Instance, "accounts": accounts, "items": items, "pending": pending})
			return
		}
		respond(w, 200, J{"items": items, "pending": pending})
	case "POST /client-web/revoke":
		if _, err := s.db.Exec("DELETE FROM client_grants WHERE registration=? AND id=?", s.registration, q.Get("device_id")); err != nil {
			fail(w, 500)
			return
		}
		respond(w, 200, J{})
	case "GET /client-web/review":
		id := q.Get("id")
		p := s.pending[id]
		if p == nil || p.Session != session || p.State == "" || p.Callback != "" {
			bad()
			return
		}
		s.review(w, id, p)
	case "POST /client-web/decision":
		id := q.Get("id")
		p := s.pending[id]
		if p == nil || p.Session != session || p.State == "" || p.Callback != "" {
			bad()
			return
		}
		delete(s.pending, id)
		result := url.Values{"state": {p.State}, "error": {"access_denied"}}
		if q.Get("decision") == "allow" {
			a := q.Get("account_id")
			if len(q["decision"]) != 1 || len(q["id"]) != 1 || len(q["account_id"]) != 1 || !s.allowed(a) || (p.Paired && p.Account != a) || len(q["scope"]) == 0 {
				bad()
				return
			}
			for _, v := range q["scope"] {
				if !slices.Contains(p.Scopes, v) {
					bad()
					return
				}
			}
			// Require explicit read consent as the baseline for this pilot.
			if !slices.Contains(q["scope"], "mail.read") {
				bad()
				return
			}
			p.Scopes = q["scope"]
			p.Account = a
			code := random(32)
			cp := *p
			cp.Until = now.Add(time.Minute)
			s.codes[digest(code)] = &cp
			result.Del("error")
			result.Set("code", code)
		}
		p.Callback = s.cfg.RedirectURI + "?" + result.Encode()
		if p.Paired {
			s.pending[id] = p
			respond(w, 200, J{})
			return
		}
		redirect(w, p.Callback)
	case "GET /client-web/send", "POST /client-web/send":
		s.confirm(w, r, q, session)
	default:
		bad()
	}
}
func redirect(w http.ResponseWriter, loc string) { w.Header().Set("Location", loc); w.WriteHeader(302) }
func (s *Server) allowed(a string) bool {
	var n int
	return slices.Contains(s.cfg.Accounts, a) && s.personalAllowed(context.Background()) && s.db.QueryRow("SELECT count(*) FROM accounts WHERE id=? AND sensitivity='personal' AND sync_status!='disabled'", a).Scan(&n) == nil && n == 1
}

var reviewPage = template.Must(template.New("grant").Parse(`<!doctype html><meta charset=utf-8><title>LetterRoost · 信巢</title><a download href="../source.tar.gz">源码 / Source · AGPL-3.0-only</a>
<h1>{{.instance}} · {{.client}}</h1><p>{{.redirect}} · {{.compare}}</p>
<form method="post" action="../client-web/decision"><input type="hidden" name="id" value="{{.id}}">
{{range .accounts}}<label><input type="radio" name="account_id" value="{{.ID}}">{{.Name}} ({{.Email}})</label>{{end}}
{{range .scopes}}<p><label><input type="checkbox" name="scope" value="{{.}}">{{.}}</label></p>{{end}}
<button name="decision" value="deny">拒绝 / Deny</button><button name="decision" value="allow">授权 / Allow</button></form>`))

func (s *Server) review(w http.ResponseWriter, id string, p *request) {
	var accounts []*db.Account
	for _, a := range s.cfg.Accounts {
		if (!p.Paired || p.Account == a) && s.allowed(a) {
			if acc, e := db.GetAccountByID(context.Background(), s.db, a); e == nil {
				accounts = append(accounts, acc)
			}
		}
	}
	render(w, reviewPage, J{"accounts": accounts, "instance": s.cfg.Instance, "client": s.cfg.ClientName, "redirect": s.cfg.RedirectURI, "compare": p.Challenge[:10], "scopes": p.Scopes, "id": id})
}
func (s *Server) token(w http.ResponseWriter, path string, q url.Values) {
	invalid := func() { respond(w, 400, J{"error": "invalid_grant"}) }
	if q.Get("client_id") != s.cfg.ClientID {
		invalid()
		return
	}
	if path == "/oauth/revoke" {
		h := digest(q.Get("token"))
		if _, err := s.db.Exec(`DELETE FROM client_grants WHERE registration=? AND
 (refresh_hash=? OR access_hash=? OR id IN (SELECT device FROM client_used_refresh WHERE hash=?))`, s.registration, h, h, h); err != nil {
			fail(w, 500)
			return
		}
		respond(w, 200, J{})
		return
	}
	a, b := random(32), random(32)
	now := s.now()
	var g grant
	var err error
	switch q.Get("grant_type") {
	case "authorization_code":
		h := digest(q.Get("code"))
		p := s.codes[h]
		delete(s.codes, h)
		v := q.Get("code_verifier")
		if p == nil || !valid32(v) || digest(v) != p.Challenge || q.Get("redirect_uri") != s.cfg.RedirectURI || !s.allowed(p.Account) {
			invalid()
			return
		}
		g = grant{ID: random(16), Account: p.Account, Scopes: p.Scopes}
		_, err = s.db.Exec(`INSERT INTO client_grants(id,registration,account,scopes,access_hash,refresh_hash,access_until,idle_until,hard_until,last_access)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, g.ID, s.registration, g.Account, strings.Join(g.Scopes, " "), digest(a), digest(b), now.Add(900*time.Second).UnixNano(), now.Add(30*24*time.Hour).UnixNano(), now.Add(90*24*time.Hour).UnixNano(), now.UnixNano())
	case "refresh_token":
		if !s.personalAllowed(context.Background()) {
			invalid()
			return
		}
		g, err = s.rotate(digest(q.Get("refresh_token")), digest(a), digest(b), now)
	default:
		invalid()
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		invalid()
		return
	}
	if err != nil {
		fail(w, 500)
		return
	}
	respond(w, 200, J{"access_token": a, "refresh_token": b, "expires_in": 900, "token_type": "Bearer", "scope": strings.Join(g.Scopes, " "), "device_id": g.ID})
}
