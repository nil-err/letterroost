package httpapi

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/clientapi"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/storage"
)

type obj = map[string]any

const cb = "https://client.example.invalid/return"

type pilot struct {
	t       *testing.T
	dir     string
	files   *storage.Manager
	store   *db.Store
	engine  *archive.Engine
	server  *httptest.Server
	session *http.Cookie
	now     time.Time
}

func mustV1(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func newPilot(t *testing.T, unknown bool) *pilot { return startPilot(t, unknown, false) }
func startPilot(t *testing.T, unknown, interactive bool) *pilot {
	return openPilot(t, t.TempDir(), time.Now().UTC(), unknown, interactive, true)
}
func openPilot(t *testing.T, dir string, clock time.Time, unknown, interactive, seed bool) *pilot {
	ctx := t.Context()
	store, e := db.Open(ctx, dir+"/db/mailhub.sqlite")
	mustV1(t, e)
	t.Cleanup(func() { store.Close() })
	files, e := storage.NewManager(dir)
	mustV1(t, e)
	t.Cleanup(func() { files.Close() })
	p := &pilot{t: t, store: store, engine: archive.NewEngine(store, files), now: clock, dir: dir, files: files}
	now := func() time.Time { return p.now }
	if interactive {
		now = time.Now
	}
	sessions, e := auth.NewSessionManager(randBytes(), auth.WithSessionClock(now))
	mustV1(t, e)
	token, _, e := sessions.Sign("test")
	mustV1(t, e)
	p.session = &http.Cookie{Name: sessions.CookieName(), Value: token}
	if seed {
		for _, a := range []string{"a", "b", "work"} {
			sensitivity := "personal"
			if a == "work" {
				sensitivity = "work"
			}
			mustV1(t, db.CreateAccount(ctx, store.DB(), &db.Account{ID: a, Name: a, Email: a + "@example.invalid", Sensitivity: sensitivity}))
			mustV1(t, db.CreateIdentity(ctx, store.DB(), &db.AccountIdentity{ID: "i" + a, AccountID: a, Email: a + "@example.invalid"}))
		}
	}
	p.server = httptest.NewUnstartedServer(nil)
	host := p.server.Listener.Addr().String()
	callback := cb
	if interactive {
		callback = "https://" + host + "/hub/callback"
	}
	server, e := NewServer(store, files, nil, p.engine, nil, nil, sessions, nil, Config{Clock: now, ClientV1: &clientapi.Config{Instance: "LetterRoost", ClientName: "Test", ClientID: "test", RedirectURI: callback, Accounts: []string{"a", "b", "work"}, UnknownDelivery: unknown}})
	mustV1(t, e)
	var handler http.Handler = server
	if interactive {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != host {
				http.NotFound(w, r)
				return
			}
			if r.URL.Path == "/mock-session" && r.Method == "POST" && r.Header.Get("Origin") == "https://"+host {
				w.Header().Set("Cache-Control", "no-store")
				http.SetCookie(w, &http.Cookie{Name: p.session.Name, Value: p.session.Value, Path: "/hub/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
				w.WriteHeader(204)
				return
			}
			if !clientapi.Matches(r.URL.Path) {
				http.NotFound(w, r)
				return
			}
			server.ServeHTTP(w, r)
		})
	}
	p.server.Config.Handler = http.StripPrefix("/hub", handler)
	if interactive {
		p.server.StartTLS()
	} else {
		p.server.Start()
	}
	t.Cleanup(p.server.Close)
	p.server.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return p
}
func randBytes() []byte { b := make([]byte, 32); rand.Read(b); return b }
func (p *pilot) receive(account, subject string) string {
	raw := "From: reader@example.invalid\r\nTo: a@example.invalid\r\nSubject: " + subject + "\r\nContent-Type: multipart/mixed; boundary=ABC\r\n\r\n--ABC\r\nContent-Type: text/plain\r\n\r\nSynthetic body\r\n--ABC\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=x.bin\r\n\r\nHELLO\r\n--ABC--\r\n"
	result, e := p.engine.IngestLocal(p.t.Context(), archive.IngestRequest{AccountID: account, Raw: strings.NewReader(raw), Category: storage.CategoryNormal, SkipWebhook: true, SkipTriage: true})
	mustV1(p.t, e)
	return result.Message.ID
}
func (p *pilot) do(status int, method, path, token string, body any, headers ...string) obj {
	p.t.Helper()
	var b bytes.Buffer
	ct := "application/json"
	switch v := body.(type) {
	case url.Values:
		ct = "application/x-www-form-urlencoded"
		b.WriteString(v.Encode())
	case string:
		mw := multipart.NewWriter(&b)
		f, e := mw.CreateFormFile("file", "sample.txt")
		mustV1(p.t, e)
		io.WriteString(f, v)
		mw.Close()
		ct = mw.FormDataContentType()
	case nil:
	default:
		mustV1(p.t, json.NewEncoder(&b).Encode(body))
	}
	r, e := http.NewRequest(method, p.server.URL+"/hub/"+path, &b)
	mustV1(p.t, e)
	r.Header.Set("Content-Type", ct)
	if token == "web" {
		r.AddCookie(p.session)
		r.Header.Set("Origin", p.server.URL)
	} else if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if len(headers) > 0 {
		r.Header.Set("Idempotency-Key", headers[0])
	}
	if len(headers) > 1 {
		r.Header.Set("If-Match", headers[1])
	}
	res, e := p.server.Client().Do(r)
	mustV1(p.t, e)
	defer res.Body.Close()
	data, e := io.ReadAll(res.Body)
	mustV1(p.t, e)
	if res.StatusCode != status {
		p.t.Fatalf("%s %s got %d expected %d", method, strings.Split(path, "?")[0], res.StatusCode, status)
	}
	if status == 302 {
		u, e := res.Location()
		mustV1(p.t, e)
		return obj{"code": u.Query().Get("code"), "state": u.Query().Get("state"), "error": u.Query().Get("error")}
	}
	if status == 204 {
		return nil
	}
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		return obj{"body": string(data)}
	}
	var j obj
	mustV1(p.t, json.Unmarshal(data, &j))
	return j
}
func (p *pilot) get(status int, path, token string) obj {
	p.t.Helper()
	return p.do(status, "GET", path, token, nil)
}
func (p *pilot) post(status int, path string, q url.Values) obj {
	p.t.Helper()
	return p.do(status, "POST", path, "web", q)
}
func pkce() (url.Values, string) {
	b64 := base64.RawURLEncoding.EncodeToString
	v := b64(randBytes())
	h := sha256.Sum256([]byte(v))
	return url.Values{"response_type": {"code"}, "client_id": {"test"}, "redirect_uri": {cb}, "state": {b64(randBytes())}, "scope": {"mail.read mail.modify mail.draft mail.send mail.organize mail.attachments"}, "code_challenge_method": {"S256"}, "code_challenge": {b64(h[:])}}, v
}
func hidden(j obj, name string) string {
	return regexp.MustCompile(`name="` + name + `" value="([^"]+)"`).FindStringSubmatch(j["body"].(string))[1]
}
func (p *pilot) authorize(pair bool, scope string) url.Values {
	q, v := pkce()
	var result obj
	decision := url.Values{"account_id": {"a"}, "decision": {"allow"}, "scope": strings.Fields(scope)}
	if pair {
		ref := p.post(201, "client-web/pair", url.Values{"account_id": {"a"}})["pairing_ref"].(string)
		q.Set("pairing_ref", ref)
		j := p.get(200, "oauth/authorize?"+q.Encode(), "")
		id := j["continue"].(string)
		p.get(400, "oauth/authorize?"+q.Encode(), "")
		p.get(202, "client-web/continue?id="+id, "")
		decision.Set("id", id)
		p.post(200, "client-web/decision", decision)
		result = p.get(302, "client-web/continue?id="+id, "")
		p.get(400, "client-web/continue?id="+id, "")
	} else {
		decision.Set("id", hidden(p.get(200, "oauth/authorize?"+q.Encode(), "web"), "id"))
		result = p.post(302, "client-web/decision", decision)
	}
	if result["state"] != q.Get("state") {
		p.t.Fatal("state mismatch")
	}
	return url.Values{"code": {result["code"].(string)}, "client_id": {"test"}, "redirect_uri": {cb}, "code_verifier": {v}, "grant_type": {"authorization_code"}}
}
func (p *pilot) grant(scopes string) obj {
	f := p.authorize(false, scopes)
	result := p.post(200, "oauth/token", f)
	p.post(400, "oauth/token", f)
	return result
}
func TestClientV1Consent(t *testing.T) {
	p := newPilot(t, false)
	if p.get(200, ".well-known/mailhub", "")["api"] != "api/v1/" {
		t.Fatal("prefix")
	}
	q, _ := pkce()
	q.Set("redirect_uri", cb+"/bad")
	p.get(400, "oauth/authorize?"+q.Encode(), "web")
	p.post(403, "client-web/pair", url.Values{"account_id": {"work"}})
	f := p.authorize(false, "mail.read")
	f.Set("code_verifier", base64.RawURLEncoding.EncodeToString(randBytes()))
	p.post(400, "oauth/token", f)
	f = p.authorize(true, "mail.read")
	j := p.post(200, "oauth/token", f)
	token := j["access_token"].(string)
	id := p.receive("a", "hello")
	other := p.receive("b", "other")
	p.get(401, "api/v1/accounts", "web")
	p.get(401, "api/v1/accounts", "fake-mcp")
	p.get(403, "api/v1/messages?account_id=b", token)
	p.get(404, "api/v1/messages/"+other, token)
	p.get(403, "api/v1/messages/"+id+"/raw", token)
	p.get(403, "api/v1/messages/"+id+"/attachments/none", token)
	p.do(403, "PATCH", "api/v1/messages/"+id+"/flags", token, obj{"read": true}, "k", `"1"`)
	p.do(403, "POST", "api/v1/drafts", token, obj{}, "new")
	refresh := url.Values{"client_id": {"test"}, "grant_type": {"refresh_token"}, "refresh_token": {j["refresh_token"].(string)}}
	fresh := p.post(200, "oauth/token", refresh)
	p.get(401, "api/v1/accounts", token)
	p.get(200, "api/v1/accounts", fresh["access_token"].(string))
	p.post(400, "oauth/token", refresh)
	p.get(401, "api/v1/accounts", fresh["access_token"].(string))
	j = p.grant("mail.read")
	revoke := url.Values{"client_id": {"test"}, "token": {j["refresh_token"].(string)}}
	p.post(200, "oauth/revoke", revoke)
	p.post(200, "oauth/revoke", revoke)
	p.get(401, "api/v1/accounts", j["access_token"].(string))
	refresh.Set("refresh_token", revoke.Get("token"))
	p.post(400, "oauth/token", refresh)
}
func TestClientV1Sync(t *testing.T) {
	p := newPilot(t, false)
	a := p.grant("mail.read mail.modify mail.organize mail.attachments")["access_token"].(string)
	b := p.grant("mail.read")["access_token"].(string)
	first := p.receive("a", "first")
	second := p.receive("a", "second")
	path := "api/v1/messages?account_id=a&limit=1"
	page := p.get(200, path, a)
	if page["sync_cursor"] != nil {
		t.Fatal("early cursor")
	}
	inserted := p.receive("a", "third")
	p.receive("b", "hidden")
	last := p.get(200, path+"&page="+page["next_page"].(string), a)
	if page["items"].([]any)[0].(obj)["id"] != second || last["items"].([]any)[0].(obj)["id"] != first {
		t.Fatal("snapshot changed")
	}
	feed := "api/v1/changes?cursor=" + last["sync_cursor"].(string)
	p.get(410, feed, b)
	for range 2 {
		events := p.get(200, feed, a)["events"].([]any)
		if len(events) != 1 || events[0].(obj)["id"] != inserted {
			t.Fatal("wrong feed")
		}
	}
	search := p.get(200, "api/v1/messages?account_id=a&q=synthetic", a)
	if len(search["items"].([]any)) != 3 || search["sync_cursor"] != nil {
		t.Fatal("search baseline")
	}
	path = "api/v1/messages/" + first
	detail := p.get(200, path, a)
	file := detail["attachments"].([]any)[0].(obj)["id"].(string)
	if p.get(200, path+"/attachments/"+file, a)["body"] != "HELLO" {
		t.Fatal("attachment")
	}
	p.get(200, path+"/raw", a)
	patch := func(status int, key string, value bool) {
		t.Helper()
		p.do(status, "PATCH", path+"/flags", a, obj{"read": value}, key, `"1"`)
	}
	patch(200, "same", true)
	patch(200, "same", true)
	patch(409, "same", false)
	patch(412, "new", false)
	f := p.do(201, "POST", "api/v1/folders", a, obj{"account_id": "a", "name": "Test"}, "add")
	p.do(204, "PUT", path+"/folders/"+f["id"].(string), a, nil, "put", `"2"`)
	if p.get(200, path, a)["version"] != float64(3) {
		t.Fatal("version")
	}
	p.get(200, "api/v1/folders?account_id=a", a)
	if len(p.get(200, feed, a)["events"].([]any)) != 4 {
		t.Fatal("changes")
	}
}
func TestClientV1Send(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(fmt.Sprint(unknown), func(t *testing.T) {
			p := newPilot(t, unknown)
			j := p.grant("mail.read mail.draft mail.send")
			a := j["access_token"].(string)
			source := p.receive("a", "test")
			cursor := p.get(200, "api/v1/messages?account_id=a", a)["sync_cursor"].(string)
			d := obj{"account_id": "a", "identity_id": "ib", "to": []string{"reader@example.invalid"}, "cc": []string{}, "bcc": []string{}, "subject": "Re", "text": "hello", "mode": "reply", "source_message_id": source}
			p.do(400, "POST", "api/v1/drafts", a, d, "bad")
			d["identity_id"] = "ia"
			draft := p.do(201, "POST", "api/v1/drafts", a, d, "new")
			id := draft["id"].(string)
			path := "api/v1/drafts/" + id
			p.do(200, "PATCH", path, a, obj{"text": "edited"}, "edit", `"1"`)
			for range 2 {
				p.do(201, "POST", path+"/attachments", a, "synthetic", "upload", `"2"`)
			}
			submit := func(status int, token, key string) obj {
				t.Helper()
				return p.do(status, "POST", path+"/send", token, obj{}, key, `"3"`)
			}
			submit(403, a, "send")
			q := url.Values{"device_id": {j["device_id"].(string)}, "draft_id": {id}}
			proof := hidden(p.get(200, "client-web/send?"+q.Encode(), "web"), "proof")
			q.Set("proof", proof)
			q.Set("decision", "allow")
			p.post(200, "client-web/send", q)
			result := submit(202, a, "send")
			b := p.grant("mail.read mail.send")["access_token"].(string)
			if submit(202, b, "other")["id"] != result["id"] {
				t.Fatal("duplicate")
			}
			events := p.get(200, "api/v1/changes?cursor="+cursor, a)["events"].([]any)
			if unknown && len(events) != 0 {
				t.Fatal("unknown operation fabricated a sent message")
			}
			if !unknown {
				if len(events) != 1 {
					t.Fatal("expected one archived reply")
				}
				msg := p.get(200, "api/v1/messages/"+events[0].(obj)["id"].(string), a)
				if msg["folder_ids"].([]any)[0] != "sent" || len(msg["attachments"].([]any)) != 1 || !strings.Contains(msg["text"].(string), "edited") {
					t.Fatal("wrong reply")
				}
			}
			state := "sent"
			if unknown {
				state = "unknown"
			}
			for _, url := range []string{"api/v1/sends/" + result["id"].(string), "api/v1/sends?draft_id=" + id + "&version=3"} {
				if p.get(200, url, a)["state"] != state {
					t.Fatal("outcome")
				}
			}
			p.do(409, "PATCH", path, a, obj{"subject": "retry"}, "retry", `"3"`)
		})
	}
}

func TestClientV1ExpiryAndPolicy(t *testing.T) {
	p := newPilot(t, false)
	ref := p.post(201, "client-web/pair", url.Values{"account_id": {"a"}})["pairing_ref"].(string)
	q, _ := pkce()
	q.Set("pairing_ref", ref)
	p.now = p.now.Add(120 * time.Second)
	p.get(400, "oauth/authorize?"+q.Encode(), "")
	q.Del("pairing_ref")
	decision := url.Values{"id": {hidden(p.get(200, "oauth/authorize?"+q.Encode(), "web"), "id")}, "decision": {"deny"}}
	if p.post(302, "client-web/decision", decision)["error"] != "access_denied" {
		t.Fatal("denial")
	}
	p.post(400, "client-web/decision", decision)
	q.Set("scope", "mail.read")
	p.post(400, "client-web/decision", url.Values{"id": {hidden(p.get(200, "oauth/authorize?"+q.Encode(), "web"), "id")}, "account_id": {"a"}, "scope": {"mail.read", "mail.send"}, "decision": {"allow"}})
	f := p.authorize(false, "mail.read")
	p.now = p.now.Add(time.Minute)
	p.post(400, "oauth/token", f)
	j := p.grant("mail.read mail.modify")
	a := j["access_token"].(string)
	id := p.receive("a", "policy")
	patch := func(status int) {
		t.Helper()
		p.do(status, "PATCH", "api/v1/messages/"+id+"/flags", a, obj{"starred": true}, "key", `"1"`)
	}
	patch(200)
	_, e := p.store.DB().Exec("UPDATE accounts SET sensitivity='work' WHERE id='a'")
	mustV1(t, e)
	patch(403)
	p.get(403, "api/v1/accounts", a)
	_, e = p.store.DB().Exec("UPDATE accounts SET sensitivity='personal' WHERE id='a'")
	mustV1(t, e)
	c := p.get(200, "api/v1/messages?account_id=a", a)["sync_cursor"].(string)
	p.now = p.now.Add(time.Hour)
	p.get(401, "api/v1/accounts", a)
	refresh := url.Values{"client_id": {"test"}, "grant_type": {"refresh_token"}, "refresh_token": {j["refresh_token"].(string)}}
	fresh := p.post(200, "oauth/token", refresh)
	a = fresh["access_token"].(string)
	p.get(410, "api/v1/changes?cursor="+c, a)
	p.post(200, "client-web/revoke", url.Values{"device_id": {j["device_id"].(string)}})
	patch(401)
	refresh.Set("refresh_token", fresh["refresh_token"].(string))
	p.post(400, "oauth/token", refresh)
}
func TestClientV1BrowserPairing(t *testing.T) {
	p := newPilot(t, false)
	for _, path := range []string{"devices", "pair"} {
		method := "GET"
		if path == "pair" {
			method = "POST"
		}
		req, e := http.NewRequest(method, p.server.URL+"/hub/client-web/"+path, strings.NewReader("account_id=a"))
		mustV1(t, e)
		req.AddCookie(p.session)
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Origin", p.server.URL)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, e := p.server.Client().Do(req)
		mustV1(t, e)
		b, e := io.ReadAll(resp.Body)
		resp.Body.Close()
		mustV1(t, e)
		wantPolicy := "no-referrer"
		if path == "devices" {
			wantPolicy = "strict-origin"
		}
		if got := resp.Header.Get("Referrer-Policy"); got != wantPolicy {
			t.Fatalf("%s policy = %q, want %q", path, got, wantPolicy)
		}
		if resp.StatusCode != 200 || path == "pair" && !bytes.HasPrefix(b, []byte("\x89PNG")) || path == "devices" && !bytes.Contains(b, []byte("Show QR")) {
			t.Fatal("missing pairing page or image")
		}
	}
}
func TestClientV1ConcurrentFlags(t *testing.T) {
	p := newPilot(t, false)
	a := p.grant("mail.read mail.modify")["access_token"].(string)
	id := p.receive("a", "race")
	path := "api/v1/messages/" + id
	ch := make(chan int, 4)
	for range 4 {
		go func() {
			r, _ := http.NewRequest("PATCH", p.server.URL+"/hub/"+path+"/flags", strings.NewReader(`{"read":true}`))
			r.Header.Set("Authorization", "Bearer "+a)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Idempotency-Key", "same")
			r.Header.Set("If-Match", `"1"`)
			resp, e := p.server.Client().Do(r)
			if e != nil {
				ch <- 0
				return
			}
			resp.Body.Close()
			ch <- resp.StatusCode
		}()
	}
	for range 4 {
		if <-ch != 200 {
			t.Error("concurrent retry")
		}
	}
	if p.get(200, path, a)["version"] != float64(2) {
		t.Fatal("duplicate update")
	}
}

// TestClientV1Loopback exposes only the synthetic protocol and a mock login.
// A nonzero duration opts into a bounded interactive window for another client.
func TestClientV1Loopback(t *testing.T) {
	p := startPilot(t, false, true)
	p.receive("a", "LetterRoost")
	p.post(204, "mock-session", url.Values{})
	p.get(404, "api/accounts", "web")
	p.get(200, ".well-known/mailhub", "")
	if raw := os.Getenv("LETTERROOST_TEST_WINDOW"); raw != "" {
		d, e := time.ParseDuration(raw)
		mustV1(t, e)
		if d <= 0 || d > 5*time.Minute {
			t.Fatal("invalid test window")
		}
		t.Logf("LetterRoost test instance %s/hub/", p.server.URL)
		select {
		case <-time.After(d):
		case <-t.Context().Done():
		}
	}
}
