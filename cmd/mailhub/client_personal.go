package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-message"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/clientapi"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/httpapi"
	"github.com/nil-err/letterroost/internal/imapsync"
	"github.com/nil-err/letterroost/internal/oauth"
	"github.com/nil-err/letterroost/internal/smtpsend"
	"github.com/nil-err/letterroost/internal/storage"
)

var errPersonal = errors.New("personal pilot requires one active, verified personal Gmail binding")

type personalMailbox struct {
	source     *db.Store
	cipher     *crypto.Cipher
	id, email  string
	generation int64
	oauth      *oauth.Manager
	smtp       smtpsend.SMTPDialer
	imap       imapsync.Dialer
}

func (m *personalMailbox) load(ctx context.Context) (*db.Account, *crypto.AccountCredentials, error) {
	a, err := db.GetAccountByID(ctx, m.source.DB(), m.id)
	if err != nil || !m.source.ReadOnly() || a.Sensitivity != db.SensitivityPersonal ||
		a.SyncStatus == "disabled" || a.SyncStatus == "auth_error" ||
		(a.ProviderType != "google" && a.ProviderType != "gmail") || a.AuthType != "oauth2" ||
		a.IMAPHost != "imap.gmail.com" || a.IMAPPort != 993 || !clientapi.PersonalAddress(a.Email) ||
		(m.email != "" && (a.Email != m.email || a.RemoteBindingGen != m.generation)) {
		return nil, nil, errPersonal
	}
	creds, err := m.cipher.DecryptCredentials(a.EncryptedCredentials)
	if err != nil || creds.Provider != oauth.ProviderGoogle || creds.Username != a.Email || creds.BoundEmail != a.Email || !creds.HasOAuthToken() {
		return nil, nil, errPersonal
	}
	if m.smtp != nil && (a.SMTPHost != "smtp.gmail.com" || a.SMTPPort != 465) {
		return nil, nil, errPersonal
	}
	return a, creds, nil
}

func (m *personalMailbox) check(ctx context.Context) error { _, _, err := m.load(ctx); return err }
func (m *personalMailbox) send(ctx context.Context, msg *smtpsend.ComposedMessage) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	a, creds, err := m.load(ctx)
	if err != nil || m.smtp == nil || msg.EnvelopeFrom != m.email || !slices.Equal(msg.RcptTo, []string{m.email}) || len(msg.BCC) != 0 {
		return errPersonal
	}
	token, err := m.oauth.PersonalGoogleToken(ctx, creds, m.email)
	if err != nil {
		return errPersonal
	}
	conn, err := m.smtp.Dial(ctx, a, smtpsend.SMTPAuth{AuthType: "oauth2", Username: m.email, AccessToken: token})
	if err != nil {
		return errPersonal
	}
	defer conn.Close()
	if m.check(ctx) != nil {
		return errPersonal
	}
	return conn.Send(ctx, m.email, []string{m.email}, bytes.NewReader(msg.Raw))
}

func pilotBase(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#%*\\") || !regexp.MustCompile(`^(/[a-zA-Z0-9_-]+)*/?$`).MatchString(u.Path) {
		return nil, errors.New("personal pilot requires an explicit HTTPS public base URL")
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	return u, nil
}

func personalHandler(base *url.URL, next http.Handler) http.Handler {
	origin := "https://" + base.Host
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.TLS == nil || r.Host != base.Host || r.URL.IsAbs() || r.URL.EscapedPath() != r.URL.Path || path.Clean(r.URL.Path) != r.URL.Path || !strings.HasPrefix(r.URL.Path, base.Path+"/") {
			http.NotFound(w, r)
			return
		}
		for key := range r.Header {
			if key == "Forwarded" || key == "X-Real-Ip" || strings.HasPrefix(key, "X-Forwarded-") {
				w.WriteHeader(403)
				return
			}
		}
		p := strings.TrimPrefix(r.URL.Path, base.Path)
		switch p {
		case "/source.tar.gz", "/health", "/api/auth/login", "/api/auth/logout", "/api/auth/me":
		default:
			if !clientapi.Matches(p) {
				http.NotFound(w, r)
				return
			}
		}
		origins := r.Header.Values("Origin")
		web := strings.HasPrefix(p, "/api/auth/") || strings.HasPrefix(p, "/client-web/") || p == "/oauth/authorize"
		if (len(origins) > 0 || web && r.Method == "POST") && (len(origins) != 1 || origins[0] != origin) {
			w.WriteHeader(403)
			return
		}
		http.StripPrefix(base.Path, next).ServeHTTP(w, r)
	})
}

func servePersonal(ctx context.Context, o serveOptions, out io.Writer, ready func(string), cipher *crypto.Cipher, secret []byte, limiter *auth.LoginLimiter, cfg httpapi.Config) error {
	if o.ClientLab || o.PersonalAccount == "" || o.PersonalDir == "" || o.AdminTOTPSecret == "" {
		return errors.New("personal pilot requires --client-personal, --client-state, TOTP and no --client-lab")
	}
	base, err := pilotBase(o.PublicBaseURL)
	if err != nil {
		return err
	}
	src, err := filepath.EvalSymlinks(o.DataDir)
	if err != nil {
		return err
	}
	src, err = filepath.Abs(src)
	if err != nil {
		return err
	}
	dir, err := filepath.EvalSymlinks(o.PersonalDir)
	if err != nil {
		return err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 || strings.HasPrefix(dir+"/", src+"/") || strings.HasPrefix(src+"/", dir+"/") {
		return errors.New("client-state must be a separate private directory")
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key"))
	if err != nil {
		return err
	}
	source, err := db.OpenClientSource(ctx, filepath.Join(src, "db", "mailhub.sqlite"))
	if err != nil {
		return err
	}
	defer source.Close()
	m := &personalMailbox{source: source, cipher: cipher, id: o.PersonalAccount}
	if o.PersonalSend {
		m.smtp = smtpsend.NewGoSMTPDialer()
		m.oauth = oauth.NewManager(source, cipher, oauth.Config{Google: oauth.ProviderConfig{ClientID: o.GoogleClientID, ClientSecret: o.GoogleClientSecret}, HTTPClient: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}})
	}
	a, _, err := m.load(ctx)
	if err != nil {
		return err
	}
	m.email, m.generation = a.Email, a.RemoteBindingGen
	binding := fmt.Sprintf("%s|%s|%s|%s|%d", base.String(), src, m.id, m.email, m.generation)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("personal-client-session-v1|" + binding))
	sessions, err := auth.NewSessionManager(mac.Sum(nil), auth.WithCookieName("__Host-letterroost"), auth.WithForceSecureCookie(true))
	if err != nil {
		return err
	}
	state, err := openPilotState(ctx, dir, binding, a, source.Path())
	if err != nil {
		return err
	}
	defer state.Close()
	files, err := storage.NewManager(filepath.Join(dir, "pilot"))
	if err != nil {
		return err
	}
	defer files.Close()
	pilot := &clientapi.Personal{Address: m.email, Source: source, Check: m.check}
	if o.PersonalSend {
		pilot.Send = m.send
		dialer := imapsync.NewGoIMAPDialer()
		dialer.TempDir = filepath.Join(dir, "pilot", "tmp")
		m.imap = dialer
		pilot.Inbox = m.inbox
	}
	cfg.ClientV1 = &clientapi.Config{Instance: base.String(), ClientID: clientapi.IOSClient, ClientName: "LetterRoost iOS", RedirectURI: clientapi.IOSCallback, Accounts: []string{m.id}, Personal: pilot}
	api, err := httpapi.NewServer(state, files, nil, archive.NewEngine(state, files), nil, nil, sessions, limiter, cfg)
	if err != nil {
		return err
	}
	ln, err := tls.Listen("tcp", o.ListenAddr, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		return err
	}
	defer ln.Close()
	return serveHTTP(ctx, ln, "https", personalHandler(base, api), cfg.Logger, out, ready, nil)
}

// Use a dedicated path, never the ordinary service's db/mailhub.sqlite.
func openPilotState(ctx context.Context, dir, binding string, a *db.Account, sourcePath string) (*db.Store, error) {
	root := filepath.Join(dir, "pilot")
	if err := os.Mkdir(root, 0700); err != nil && !os.IsExist(err) {
		return nil, err
	}
	if st, err := os.Lstat(root); err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return nil, errPersonal
	}
	sourceInfo, err := os.Stat(sourcePath)
	if err != nil {
		return nil, err
	}
	file := filepath.Join(root, "client.sqlite")
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if st, err := os.Lstat(file + suffix); !os.IsNotExist(err) && (err != nil || !st.Mode().IsRegular() || os.SameFile(st, sourceInfo)) {
			return nil, errPersonal
		}
	}
	store, err := db.Open(ctx, file)
	if err != nil {
		return nil, err
	}
	if _, err = store.DB().Exec("PRAGMA synchronous=FULL"); err != nil {
		store.Close()
		return nil, err
	}
	err = store.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("CREATE TABLE IF NOT EXISTS pilot_binding (id INTEGER PRIMARY KEY, hash TEXT NOT NULL)"); err != nil {
			return err
		}
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(binding)))
		var prior string
		err := tx.QueryRow("SELECT hash FROM pilot_binding WHERE id=1").Scan(&prior)
		if err == nil && prior == hash {
			return nil
		}
		if err != sql.ErrNoRows {
			return errPersonal
		}
		var count int
		if tx.QueryRow("SELECT count(*) FROM accounts").Scan(&count) != nil || count != 0 {
			return errPersonal
		}
		if _, err = tx.Exec("INSERT INTO pilot_binding VALUES(1,?)", hash); err != nil {
			return err
		}
		if err = db.CreateAccount(ctx, tx, &db.Account{ID: a.ID, Name: "Personal Gmail", Email: a.Email}); err != nil {
			return err
		}
		return db.CreateIdentity(ctx, tx, &db.AccountIdentity{ID: "self", AccountID: a.ID, Email: a.Email, IsDefault: true})
	})
	if err != nil {
		store.Close()
		return nil, err
	}
	return store, nil
}

// inbox independently checks Gmail membership on explicit inbox reads in
// self-send mode. A Sent row, local folder flag or SMTP response is never
// evidence of delivery. The window limits upstream reads to five UID slots.
func (m *personalMailbox) inbox(ctx context.Context) (map[string]clientapi.PersonalReceipt, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	a, creds, err := m.load(ctx)
	if err != nil || m.imap == nil {
		return nil, errPersonal
	}
	token, err := m.oauth.PersonalGoogleToken(ctx, creds, m.email)
	if err != nil {
		return nil, errPersonal
	}
	conn, err := m.imap.Dial(ctx, a, imapsync.AuthCredentials{AuthType: "oauth2", Username: m.email, AccessToken: token})
	if err != nil {
		return nil, errPersonal
	}
	defer conn.Close()
	status, err := conn.Select(ctx, "INBOX", true)
	if err != nil || status.UIDNext == 0 || status.UIDValidity == 0 {
		return nil, errPersonal
	}
	first := uint32(1)
	if status.UIDNext > 5 {
		first = status.UIDNext - 5
	}
	ids, err := conn.UIDSearchSince(ctx, first)
	if err != nil {
		return nil, errPersonal
	}
	result := map[string]clientapi.PersonalReceipt{}
	counts := map[clientapi.PersonalReceipt]int{}
	seen := map[uint32]bool{}
	for _, uid := range ids {
		if uid < first || uid >= status.UIDNext || seen[uid] {
			continue
		}
		seen[uid] = true
		fetched := false
		err = conn.FetchRawPeek(ctx, uid, func(meta imapsync.MessageMeta, r io.Reader) error {
			if fetched || meta.UID != uid {
				return errPersonal
			}
			fetched = true
			hash := sha256.New()
			stream := io.TeeReader(r, hash)
			receipt, ok := personalReceipt(stream, m.email)
			if _, err := io.Copy(io.Discard, stream); err != nil {
				return err
			}
			if ok {
				counts[receipt]++
				result[fmt.Sprintf("%x", hash.Sum(nil))] = receipt
			}
			return nil
		})
		if err != nil || !fetched {
			return nil, errPersonal
		}
	}
	// Count before joining with the archive. Two UIDs can have identical
	// bytes, or differ only in transport headers with just one archived.
	for hash, receipt := range result {
		if counts[receipt] != 1 {
			delete(result, hash)
		}
	}
	return result, m.check(ctx)
}

// Only the single-part plain text produced by the personal composer is
// eligible. Ordinary archive parsing intentionally tolerates broken MIME.
func personalReceipt(r io.Reader, owner string) (clientapi.PersonalReceipt, bool) {
	var empty clientapi.PersonalReceipt
	entity, err := message.Read(r)
	if err != nil {
		return empty, false
	}
	h := entity.Header
	for _, field := range []string{"From", "To"} {
		values := h.Values(field)
		if len(values) != 1 {
			return empty, false
		}
		addr, err := mail.ParseAddress(values[0])
		if err != nil || addr.Address != owner {
			return empty, false
		}
	}
	if len(h.Values("Subject")) != 1 || h.Has("Cc") || h.Has("Bcc") ||
		len(h.Values("Content-Type")) > 1 || len(h.Values("Content-Transfer-Encoding")) > 1 {
		return empty, false
	}
	media, _, err := h.ContentType()
	if err != nil || media != "text/plain" {
		return empty, false
	}
	subject, err := h.Text("Subject")
	if err != nil || subject == "" || !utf8.ValidString(subject) {
		return empty, false
	}
	const limit = 4 << 20
	body, err := io.ReadAll(io.LimitReader(entity.Body, limit+1))
	if err != nil || len(body) > limit || !utf8.Valid(body) {
		return empty, false
	}
	// SMTP terminates the last DATA line with CRLF. Preserve every other
	// space and newline, and normalize line endings as the client does.
	text := strings.ReplaceAll(strings.TrimSuffix(string(body), "\r\n"), "\r\n", "\n")
	if text == "" {
		return empty, false
	}
	return clientapi.PersonalReceipt{Subject: subject, Text: text}, true
}
