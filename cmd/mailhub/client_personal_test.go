package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

type pilotJSON = map[string]any

// Synthetic Gmail-only validator fixture. All transports use local test doubles.
const syntheticSelf = "syntheticletterroost00000000000000000000000000@gmail.com"

type pilotSMTP struct {
	count   atomic.Int32
	unknown atomic.Bool
}

func (s *pilotSMTP) Dial(_ context.Context, a *db.Account, auth smtpsend.SMTPAuth) (smtpsend.SMTPClient, error) {
	if a.SMTPHost != "smtp.gmail.com" || auth.Username != syntheticSelf || auth.AccessToken != "fixture-access" || auth.AuthType != "oauth2" {
		return nil, errors.New("wrong upstream")
	}
	return s, nil
}
func (s *pilotSMTP) Close() error { return nil }
func (s *pilotSMTP) Send(_ context.Context, from string, to []string, r io.Reader) error {
	msg, err := mail.ReadMessage(r)
	if err != nil || from != syntheticSelf || !slices.Equal(to, []string{syntheticSelf}) || msg.Header.Get("Cc") != "" || msg.Header.Get("Bcc") != "" || msg.Header.Get("Reply-To") != "" {
		return errors.New("unsafe envelope")
	}
	for _, h := range []string{"From", "To"} {
		list, err := msg.Header.AddressList(h)
		if err != nil || len(list) != 1 || list[0].Address != syntheticSelf {
			return errors.New("unexpected header")
		}
	}
	s.count.Add(1)
	if s.unknown.Load() {
		return context.DeadlineExceeded
	}
	return nil
}

func TestPersonalBoundary(t *testing.T) {
	for _, raw := range []string{"http://test.invalid", "https://u@test.invalid", "https://test.invalid/mail/%2e", "https://test.invalid/../", "https://test.invalid/?q", "https://test.invalid/#f", "https://test.invalid//"} {
		if _, err := pilotBase(raw); err == nil {
			t.Fatal(raw)
		}
	}
	u, _ := pilotBase("https://test.invalid/hub/")
	h := personalHandler(u, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/accounts" {
			t.Error("unexpected route")
		}
		w.WriteHeader(204)
	}))
	for _, tc := range []struct {
		url, origin, proxy string
		status             int
	}{
		{"https://test.invalid/hub/api/v1/accounts", "", "", 204},
		{"https://test.invalid/api/v1/accounts", "", "", 404},
		{"https://test.invalid/hub/api/compose/send", "", "", 404},
		{"https://test.invalid/hub/mcp", "", "", 404},
		{"https://test.invalid/hub/api/webhooks", "", "", 404},
		{"http://test.invalid/hub/api/v1/accounts", "", "", 404},
		{"https://other.invalid/hub/api/v1/accounts", "", "", 404},
		{"https://test.invalid/hub/api/v1/accounts", "https://other.invalid", "", 403},
		{"https://test.invalid/hub/api/v1/accounts", "", "X-Forwarded-Host", 403},
		{"https://test.invalid/hub/api/v1/../accounts", "", "", 404},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", tc.url, nil)
		r.URL.Scheme = ""
		r.URL.Host = ""
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if tc.proxy != "" {
			r.Header.Set(tc.proxy, "test.invalid")
		}
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s got %d", tc.url, w.Code)
		}
	}
}

func TestPersonalPilot(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	src, dir := t.TempDir(), t.TempDir()
	filename := src + "/db/mailhub.sqlite"
	writer, err := db.Open(ctx, filename)
	must(err)
	defer writer.Close()
	files, err := storage.NewManager(src)
	must(err)
	defer files.Close()
	engine := archive.NewEngine(writer, files)
	cipher, err := crypto.New(make([]byte, 32))
	must(err)
	enc, err := cipher.EncryptCredentials(&crypto.AccountCredentials{Provider: "google", Username: syntheticSelf, BoundEmail: syntheticSelf, RefreshToken: "fixture-refresh"})
	must(err)
	a := &db.Account{ID: "a", Name: "a", Email: syntheticSelf, ProviderType: "google", AuthType: "oauth2", EncryptedCredentials: enc, IMAPHost: "imap.gmail.com", SMTPHost: "smtp.gmail.com"}
	must(db.CreateAccount(ctx, writer.DB(), a))
	must(db.CreateAccount(ctx, writer.DB(), &db.Account{ID: "work", Name: "work", Sensitivity: "work"}))
	source, err := db.OpenClientSource(ctx, filename)
	must(err)
	defer source.Close()
	if _, err := source.DB().Exec("UPDATE accounts SET name='bad'"); err == nil {
		t.Fatal("source writable")
	}
	smtp := new(pilotSMTP)
	imap := new(pilotIMAP)
	var verified atomic.Bool
	google := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.PostFormValue("refresh_token") != "fixture-refresh" {
				w.WriteHeader(401)
				return
			}
			io.WriteString(w, `{"access_token":"fixture-access"}`)
		case "/profile":
			if r.Header.Get("Authorization") != "Bearer fixture-access" {
				w.WriteHeader(403)
				return
			}
			json.NewEncoder(w).Encode(pilotJSON{"email": syntheticSelf, "email_verified": verified.Load()})
		default:
			w.WriteHeader(404)
		}
	}))
	defer google.Close()
	m := &personalMailbox{id: "a", email: a.Email, generation: a.RemoteBindingGen, source: source, cipher: cipher, smtp: smtp, imap: imap,
		oauth: oauth.NewManager(source, cipher, oauth.Config{HTTPClient: google.Client(), Google: oauth.ProviderConfig{ClientID: "fixture", TokenURL: google.URL + "/token", UserInfoURL: google.URL + "/profile"}})}
	if m.send(ctx, &smtpsend.ComposedMessage{EnvelopeFrom: a.Email, RcptTo: []string{a.Email}}) == nil {
		t.Fatal("unverified profile")
	}
	verified.Store(true)
	t.Run("isolated listener", func(t *testing.T) {
		// Use only the temporary loopback fixture certificate and its trust pool.
		private := t.TempDir()
		cert := google.TLS.Certificates[0]
		key, e := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
		if e != nil {
			t.Fatal(e)
		}
		for name, block := range map[string]*pem.Block{"client.crt": {Type: "CERTIFICATE", Bytes: cert.Certificate[0]}, "client.key": {Type: "PRIVATE KEY", Bytes: key}} {
			if e = os.WriteFile(private+"/"+name, pem.EncodeToMemory(block), 0600); e != nil {
				t.Fatal(e)
			}
		}
		options := serveOptions{PersonalAccount: "a", PersonalDir: private, DataDir: src, ListenAddr: "127.0.0.1:0", PublicBaseURL: "https://127.0.0.1/hub/", MasterKey: strings.Repeat("0", 64), AdminTOTPSecret: "JBSWY3DPEHPK3PXP", AdminPasswordHash: "login-disabled-for-probe"}
		run, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		reached := false
		err := serveWithContext(run, options, io.Discard, io.Discard, func(address string) {
			defer cancel()
			req, e := http.NewRequestWithContext(run, "GET", "https://"+address+"/hub/.well-known/mailhub", nil)
			if e != nil {
				t.Fatal(e)
			}
			req.Host = "127.0.0.1"
			res, e := google.Client().Do(req)
			if e != nil {
				t.Fatal(e)
			}
			defer res.Body.Close()
			var reply struct {
				Capabilities []string `json:"capabilities"`
			}
			if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&reply) != nil || !slices.Equal(reply.Capabilities, []string{"sync", "pairing"}) {
				t.Fatal("unexpected discovery")
			}
			reached = true
		})
		if err != nil || !reached {
			t.Fatal("personal listener", err)
		}
		if _, e = os.Stat(src + "/pilot"); !os.IsNotExist(e) {
			t.Fatal("pilot in archive")
		}
		options.PersonalAccount = "work"
		if !errors.Is(serveWithContext(ctx, options, io.Discard, io.Discard, nil), errPersonal) {
			t.Fatal("work accepted")
		}
	})
	var state *db.Store
	var web *http.Cookie
	var server *httptest.Server
	var fs *storage.Manager
	closePilot := func() { server.Close(); fs.Close(); state.Close() }
	hash, err := auth.HashPassword("fixture-password")
	must(err)
	const totp = "JBSWY3DPEHPK3PXP"
	open := func(write bool) {
		state, err = openPilotState(ctx, dir, "fixture", a, filename)
		must(err)
		fs, err = storage.NewManager(dir + "/pilot")
		must(err)
		sessions, err := auth.NewSessionManager(make([]byte, 32))
		must(err)
		p := &clientapi.Personal{Address: a.Email, Source: source, Check: m.check}
		if write {
			p.Send = m.send
			p.Inbox = m.inbox
		}
		cfg := httpapi.Config{AdminPasswordHash: hash, AdminTOTPSecret: totp, ClientV1: &clientapi.Config{ClientID: clientapi.IOSClient, ClientName: "iOS", RedirectURI: clientapi.IOSCallback, Instance: "fixture", Accounts: []string{"a"}, Personal: p}}
		api, err := httpapi.NewServer(state, fs, nil, archive.NewEngine(state, fs), nil, nil, sessions, nil, cfg)
		must(err)
		server = httptest.NewUnstartedServer(nil)
		base, err := pilotBase("https://" + server.Listener.Addr().String() + "/hub/")
		must(err)
		server.Config.Handler = personalHandler(base, api)
		server.StartTLS()
		server.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	open(false)
	defer func() { closePilot() }()
	do := func(want int, method, path, token string, body any, h ...string) pilotJSON {
		t.Helper()
		var buf bytes.Buffer
		typ := "application/json"
		switch v := body.(type) {
		case url.Values:
			buf.WriteString(v.Encode())
			typ = "application/x-www-form-urlencoded"
		case nil:
		default:
			must(json.NewEncoder(&buf).Encode(body))
		}
		req, err := http.NewRequest(method, server.URL+"/hub/"+path, &buf)
		must(err)
		req.Header.Set("Content-Type", typ)
		if token == "web" {
			req.Header.Set("Origin", server.URL)
			req.Header.Set("Accept", "text/html")
			if web != nil {
				req.AddCookie(web)
			}
		} else if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if len(h) > 0 {
			req.Header.Set("Idempotency-Key", h[0])
		}
		if len(h) > 1 {
			req.Header.Set("If-Match", h[1])
		}
		res, err := server.Client().Do(req)
		must(err)
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		must(err)
		if res.StatusCode != want {
			t.Fatalf("%s %s got %d want %d", method, strings.Split(path, "?")[0], res.StatusCode, want)
		}
		if cookies := res.Cookies(); len(cookies) > 0 {
			web = cookies[0]
		}
		if want == 302 {
			loc, err := res.Location()
			must(err)
			if !strings.HasPrefix(loc.String(), clientapi.IOSCallback+"?") || len(loc.Query()) != 2 || loc.Query().Get("code") == "" {
				t.Fatal("callback")
			}
			return pilotJSON{"state": loc.Query().Get("state"), "code": loc.Query().Get("code")}
		}
		if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
			return pilotJSON{"html": string(raw)}
		}
		var j pilotJSON
		must(json.Unmarshal(raw, &j))
		return j
	}
	get := func(status int, path, token string) pilotJSON { t.Helper(); return do(status, "GET", path, token, nil) }
	post := func(status int, path string, v url.Values) pilotJSON {
		t.Helper()
		return do(status, "POST", path, "web", v)
	}
	hidden := func(page pilotJSON, k string) string {
		t.Helper()
		match := regexp.MustCompile(`name="` + k + `" value="([^"]+)"`).FindStringSubmatch(page["html"].(string))
		if match == nil {
			t.Fatalf("missing %s", k)
		}
		return match[1]
	}
	get(200, "client-web/devices", "web")
	code, err := auth.GenerateTOTP(totp, time.Now())
	must(err)
	post(303, "client-web/devices", url.Values{"username": {"admin"}, "password": {"fixture-password"}, "totp_code": {code}})
	random := func() string { b := make([]byte, 32); rand.Read(b); return base64.RawURLEncoding.EncodeToString(b) }
	authRequest := func(scopes string) (url.Values, string) {
		v := random()
		sum := sha256.Sum256([]byte(v))
		return url.Values{"client_id": {clientapi.IOSClient}, "redirect_uri": {clientapi.IOSCallback}, "response_type": {"code"}, "scope": {scopes}, "state": {random()}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}}, v
	}
	const writeScopes = "mail.read mail.draft mail.send"
	for k, v := range map[string]string{"client_id": "test", "redirect_uri": clientapi.IOSCallback + "/", "code_challenge_method": "plain", "state": "x", "scope": writeScopes} {
		q, _ := authRequest("mail.read")
		q.Set(k, v)
		get(400, "oauth/authorize?"+q.Encode(), "web")
	}
	grant := func(scopes, wrong string) pilotJSON {
		q, v := authRequest(scopes)
		id := hidden(get(200, "oauth/authorize?"+q.Encode(), "web"), "id")
		result := post(302, "client-web/decision", url.Values{"account_id": {"a"}, "scope": strings.Fields(scopes), "decision": {"allow"}, "id": {id}})
		if result["state"] != q.Get("state") {
			t.Fatal("state")
		}
		exchange := url.Values{"code": {result["code"].(string)}, "grant_type": {"authorization_code"}, "client_id": {clientapi.IOSClient}, "redirect_uri": {clientapi.IOSCallback}, "code_verifier": {v}}
		if wrong != "" {
			exchange.Set(wrong, random())
			return post(400, "oauth/token", exchange)
		}
		j := post(200, "oauth/token", exchange)
		post(400, "oauth/token", exchange)
		return j
	}
	for _, k := range []string{"client_id", "redirect_uri", "code_verifier"} {
		grant("mail.read", k)
	}
	read := grant("mail.read", "")["access_token"].(string)
	get(403, "api/v1/messages?account_id=work", read)
	do(403, "POST", "api/v1/drafts", read, pilotJSON{}, "key")
	do(403, "PATCH", "api/v1/messages/x/flags", read, pilotJSON{}, "key", `"1"`)
	cursor := get(200, "api/v1/messages?account_id=a", read)["sync_cursor"].(string)
	closePilot()
	open(true)
	j := grant(writeScopes, "")
	token := j["access_token"].(string)
	draft := pilotJSON{"account_id": "a", "identity_id": "self", "to": []string{syntheticSelf}, "cc": []string{}, "bcc": []string{}, "subject": "Fixture", "text": "one"}
	for k, v := range map[string]any{"identity_id": "alias", "to": []string{syntheticSelf, syntheticSelf}, "cc": []string{syntheticSelf}, "bcc": []string{"b@example.invalid"}, "mode": "reply", "subject": "a\r\nBcc: b@example.invalid", "reply_to": "b@example.invalid"} {
		old, ok := draft[k]
		draft[k] = v
		do(400, "POST", "api/v1/drafts", token, draft, "bad")
		if ok {
			draft[k] = old
		} else {
			delete(draft, k)
		}
	}
	for i, want := range []string{"sent", "unknown"} {
		smtp.unknown.Store(i == 1)
		id := do(201, "POST", "api/v1/drafts", token, draft, fmt.Sprintf("create%d", i))["id"].(string)
		path := "api/v1/drafts/" + id
		confirm := func() {
			q := url.Values{"device_id": {j["device_id"].(string)}, "draft_id": {id}}
			page := get(200, "client-web/send?"+q.Encode(), "web")
			q.Set("proof", hidden(page, "proof"))
			q.Set("decision", "allow")
			post(200, "client-web/send", q)
		}
		confirm()
		do(200, "PATCH", path, token, pilotJSON{"text": "edited"}, fmt.Sprintf("edit%d", i), `"1"`)
		submit := func(status int, key string) pilotJSON {
			return do(status, "POST", path+"/send", token, pilotJSON{}, key, `"2"`)
		}
		key := fmt.Sprintf("send%d", i)
		submit(403, key)
		confirm()
		result := submit(202, key)
		op := result["id"].(string)
		closePilot()
		open(true)
		if get(200, "api/v1/sends/"+op, token)["state"] != want || get(200, "api/v1/sends?draft_id="+id+"&version=2", token)["id"] != op || submit(202, key)["id"] != op || submit(202, key+"2")["id"] != op || smtp.count.Load() != int32(i+1) {
			t.Fatal("send recovery")
		}
		if events := get(200, "api/v1/changes?cursor="+cursor, read)["events"].([]any); len(events) != 0 {
			t.Fatal("fabricated arrival")
		}
	}
	// Only the independent upstream fixture writes mail. A Sent copy and an
	// unrelated mailbox cannot satisfy a self-delivery check.
	ingest := func(account, body string, sent bool) string {
		raw := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: Fixture\r\n\r\n%s\r\n", syntheticSelf, syntheticSelf, body)
		req := archive.IngestRequest{AccountID: account, Raw: strings.NewReader(raw), SkipTriage: true, SkipWebhook: true, IsSent: sent}
		if !sent {
			req.IMAPMailbox = "INBOX"
			req.IMAPUID = 42
			req.IMAPUIDValidity = 1
		}
		result, err := engine.IngestLocal(ctx, req)
		must(err)
		return result.Message.ID
	}
	foreign := ingest("work", "other", false)
	get(404, "api/v1/messages/"+foreign, read)
	ingest("a", "sent-copy", true)
	inbox := "api/v1/messages?account_id=a&folder_id=inbox"
	if len(get(200, inbox, read)["items"].([]any)) != 0 {
		t.Fatal("sent as arrival")
	}
	received := ingest("a", "edited", false)
	imap.body.Store("wrong")
	if len(get(200, inbox, read)["items"].([]any)) != 0 {
		t.Fatal("wrong upstream content")
	}
	imap.body.Store("edited")
	items := get(200, inbox, read)["items"].([]any)
	detail := get(200, "api/v1/messages/"+received, read)
	if len(items) != 1 || items[0].(pilotJSON)["id"] != received || detail["from"] != syntheticSelf || detail["to"].([]any)[0] != syntheticSelf || strings.TrimSpace(detail["text"].(string)) != "edited" || detail["subject"] != "Fixture" {
		t.Fatal("independent inbox")
	}
	if len(get(200, "api/v1/changes?cursor="+cursor, read)["events"].([]any)) != 2 {
		t.Fatal("source delta")
	}
	// Each archived variant looks identical through the normal summary and detail.
	original := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: Fixture\r\n\r\nedited\r\n", syntheticSelf, syntheticSelf)
	for _, tc := range []struct {
		name, raw string
		uid       uint32
		second    string
		want      int
	}{
		{"unique", original, 42, "", 1},
		{"two UIDs", original, 42, original, 0},
		{"second UID not archived", original, 42, "X-Fixture: extra\r\n" + original, 0},
		{"two senders", strings.Replace(original, syntheticSelf, syntheticSelf+", other@example.invalid", 1), 40, "", 0},
		{"leading whitespace", strings.Replace(original, "edited", "   edited", 1), 39, "", 0},
		{"encoded whitespace", "Content-Transfer-Encoding: quoted-printable\r\n" + strings.Replace(original, "edited", "=20edited", 1), 38, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raws := map[uint32]string{tc.uid: tc.raw}
			if tc.second != "" {
				raws[41] = tc.second
			}
			if tc.raw != original {
				result, err := engine.IngestLocal(ctx, archive.IngestRequest{AccountID: "a", Raw: strings.NewReader(tc.raw), SkipTriage: true, SkipWebhook: true, IMAPMailbox: "INBOX", IMAPUID: int64(tc.uid), IMAPUIDValidity: 1})
				if err != nil {
					t.Fatal(err)
				}
				detail := get(200, "api/v1/messages/"+result.Message.ID, read)
				if detail["text"] != "edited" || detail["from"] != syntheticSelf {
					t.Fatal("ordinary detail changed")
				}
			}
			imap.evidence.Store(raws)
			if got := len(get(200, inbox, read)["items"].([]any)); got != tc.want {
				t.Errorf("got %d candidates, want %d", got, tc.want)
			}
		})
	}
	post(200, "client-web/revoke", url.Values{"device_id": {j["device_id"].(string)}})
	closePilot()
	open(true)
	get(401, "api/v1/accounts", token)
	post(400, "oauth/token", url.Values{"client_id": {clientapi.IOSClient}, "grant_type": {"refresh_token"}, "refresh_token": {j["refresh_token"].(string)}})
	second := grant(writeScopes, "")["access_token"].(string)
	closePilot()
	open(false)
	get(401, "api/v1/accounts", second)
	get(200, "api/v1/accounts", read)
	_, err = writer.DB().Exec("UPDATE accounts SET sensitivity='work' WHERE id='a'")
	must(err)
	get(403, "api/v1/accounts", read)
	if m.check(ctx) == nil {
		t.Fatal("work accepted")
	}
}

// Only implement read-only calls. Any cleanup, flag write or APPEND panics.
type pilotIMAP struct {
	imapsync.IMAPSession
	body     atomic.Value
	evidence atomic.Value
}

func (i *pilotIMAP) Dial(_ context.Context, a *db.Account, auth imapsync.AuthCredentials) (imapsync.IMAPSession, error) {
	if a.IMAPHost != "imap.gmail.com" || auth.Username != syntheticSelf || auth.AccessToken != "fixture-access" {
		return nil, errPersonal
	}
	return i, nil
}
func (i *pilotIMAP) Close() error { return nil }
func (i *pilotIMAP) Select(_ context.Context, box string, readOnly bool) (*imapsync.MailboxStatus, error) {
	if box != "INBOX" || !readOnly {
		return nil, errPersonal
	}
	return &imapsync.MailboxStatus{UIDNext: 43, UIDValidity: 1}, nil
}
func (i *pilotIMAP) UIDSearchSince(_ context.Context, first uint32) ([]uint32, error) {
	if first != 38 {
		return nil, errPersonal
	}
	if raws, ok := i.evidence.Load().(map[uint32]string); ok {
		ids := []uint32{}
		for uid := range raws {
			ids = append(ids, uid)
		}
		return ids, nil
	}
	if i.body.Load() == nil {
		return nil, nil
	}
	return []uint32{42}, nil
}
func (i *pilotIMAP) FetchRawPeek(_ context.Context, uid uint32, fn func(imapsync.MessageMeta, io.Reader) error) error {
	if raws, ok := i.evidence.Load().(map[uint32]string); ok {
		return fn(imapsync.MessageMeta{UID: uid}, strings.NewReader(raws[uid]))
	}
	if uid != 42 {
		return errPersonal
	}
	raw := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: Fixture\r\n\r\n%s\r\n", syntheticSelf, syntheticSelf, i.body.Load())
	return fn(imapsync.MessageMeta{UID: uid}, strings.NewReader(raw))
}

func TestPersonalReceipt(t *testing.T) {
	headers := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: Fixture\r\n", syntheticSelf, syntheticSelf)
	raw := headers + "Content-Transfer-Encoding: quoted-printable\r\n\r\n=20edited=20\r\n\r\n"
	receipt, ok := personalReceipt(strings.NewReader(raw), syntheticSelf)
	if !ok || receipt.Text != " edited \n" || receipt.Subject != "Fixture" {
		t.Fatal("decoded whitespace lost")
	}
	for _, invalid := range []string{
		"From: other@example.invalid\r\n" + raw,
		strings.Replace(raw, "From:", "X-From:", 1),
		headers + "Content-Transfer-Encoding: base64\r\n\r\n!",
		headers + "\r\n",
	} {
		if _, ok := personalReceipt(strings.NewReader(invalid), syntheticSelf); ok {
			t.Fatal("accepted missing or ambiguous evidence")
		}
	}
}
