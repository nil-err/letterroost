package httpapi

import (
	"bytes"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/db"
)

func (p *pilot) stop() {
	p.server.Close()
	mustV1(p.t, p.files.Close())
	mustV1(p.t, p.store.Close())
}

func (p *pilot) restart() *pilot {
	p.stop()
	return openPilot(p.t, p.dir, p.now, false, false, false)
}

func refreshForm(j obj) url.Values {
	return url.Values{"client_id": {"test"}, "grant_type": {"refresh_token"}, "refresh_token": {j["refresh_token"].(string)}}
}

func TestClientV1RestartSync(t *testing.T) {
	p := newPilot(t, false)
	j := p.grant("mail.read")
	a := j["access_token"].(string)
	other := p.grant("mail.read")["access_token"].(string)
	q, v := pkce()
	id := hidden(p.get(200, "oauth/authorize?"+q.Encode(), "web"), "id")
	code := p.post(302, "client-web/decision", url.Values{"id": {id}, "account_id": {"b"}, "scope": {"mail.read"}, "decision": {"allow"}})
	b := p.post(200, "oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code["code"].(string)}, "client_id": {"test"}, "code_verifier": {v}, "redirect_uri": {cb}})["access_token"].(string)
	p.receive("a", "first")
	cursor := p.get(200, "api/v1/messages?account_id=a", a)["sync_cursor"].(string)
	feed := "api/v1/changes?cursor=" + cursor
	mid := p.receive("a", "after snapshot")
	p.receive("b", "invisible")
	p = p.restart()
	if len(p.get(200, "client-web/devices", "web")["items"].([]any)) != 3 {
		t.Fatal("lost devices")
	}
	p.get(410, feed, other)
	p.get(410, feed, b)
	p.get(404, "api/v1/messages/"+mid, b)
	p.get(403, "api/v1/messages?account_id=a", b)
	page := p.get(200, feed, a)
	events := page["events"].([]any)
	if len(events) != 1 || events[0].(obj)["id"] != mid {
		t.Fatal("incorrect feed after restart")
	}
	p.now = p.now.Add(900 * time.Second)
	p = p.restart()
	p.get(401, feed, a)
	fresh := p.post(200, "oauth/token", refreshForm(j))
	p = p.restart()
	token := fresh["access_token"].(string)
	if len(p.get(200, "api/v1/changes?cursor="+page["next_cursor"].(string), token)["events"].([]any)) != 0 {
		t.Fatal("duplicate event")
	}
	if p.get(200, feed, token)["events"].([]any)[0].(obj)["event_id"] != events[0].(obj)["event_id"] {
		t.Fatal("unstable replay")
	}
	p.now = p.now.Add(45 * time.Minute)
	p = p.restart()
	fresh = p.post(200, "oauth/token", refreshForm(fresh))
	p.get(410, feed, fresh["access_token"].(string))
}

func TestClientV1RestartGrantLifecycle(t *testing.T) {
	for _, scenario := range []string{"replay", "web", "oauth", "idle", "absolute"} {
		t.Run(scenario, func(t *testing.T) {
			p := newPilot(t, false)
			j := p.grant("mail.read")
			old := refreshForm(j)
			fresh := p.post(200, "oauth/token", old)
			p = p.restart()
			p.get(401, "api/v1/accounts", j["access_token"].(string))
			p.get(200, "api/v1/accounts", fresh["access_token"].(string))
			switch scenario {
			case "replay":
				p.post(400, "oauth/token", old)
			case "web":
				p.post(200, "client-web/revoke", url.Values{"device_id": {j["device_id"].(string)}})
			case "oauth":
				p.post(200, "oauth/revoke", url.Values{"client_id": {"test"}, "token": {fresh["refresh_token"].(string)}})
			case "idle":
				p.now = p.now.Add(30 * 24 * time.Hour)
			case "absolute":
				for range 4 {
					p.now = p.now.Add(22 * 24 * time.Hour)
					fresh = p.post(200, "oauth/token", refreshForm(fresh))
				}
				p.now = p.now.Add(2 * 24 * time.Hour)
			}
			p = p.restart()
			p.get(401, "api/v1/accounts", fresh["access_token"].(string))
			p.post(400, "oauth/token", refreshForm(fresh))
			p.post(400, "oauth/token", old)
			if len(p.get(200, "client-web/devices", "web")["items"].([]any)) != 0 {
				t.Fatal("grant survived")
			}
		})
	}
}

func TestClientV1RestartTransient(t *testing.T) {
	p := newPilot(t, false)
	j := p.grant("mail.read mail.draft mail.send")
	token := j["access_token"].(string)
	d := p.do(201, "POST", "api/v1/drafts", token, obj{"account_id": "a", "identity_id": "ia", "to": []string{"reader@example.invalid"}, "cc": []string{}, "bcc": []string{}, "subject": "test", "text": "hello"}, "create")
	id := d["id"].(string)
	q := url.Values{"device_id": {j["device_id"].(string)}, "draft_id": {id}}
	q.Set("proof", hidden(p.get(200, "client-web/send?"+q.Encode(), "web"), "proof"))
	q.Set("decision", "allow")
	p.post(200, "client-web/send", q)
	f := p.authorize(false, "mail.read")
	pair, _ := pkce()
	pair.Set("pairing_ref", p.post(201, "client-web/pair", url.Values{"account_id": {"a"}})["pairing_ref"].(string))
	p = p.restart()
	p.post(400, "oauth/token", f)
	p.get(400, "oauth/authorize?"+pair.Encode(), "web")
	p.post(403, "client-web/send", q)
	p.do(403, "POST", "api/v1/drafts/"+id+"/send", token, obj{}, "submit", `"1"`)
}

func TestClientV1RestoreOffline(t *testing.T) {
	p := newPilot(t, false)
	before := p.grant("mail.read")
	j := p.post(200, "oauth/token", refreshForm(before))
	token := j["access_token"].(string)
	cursor := p.get(200, "api/v1/messages?account_id=a", token)["sync_cursor"].(string)
	restored := t.TempDir()
	mustV1(t, os.Mkdir(restored+"/db", 0700))
	path := restored + "/db/mailhub.sqlite"
	_, err := db.BackupDatabase(t.Context(), db.BackupOptions{DataDir: p.dir, OutputPath: path})
	mustV1(t, err)
	data, err := os.ReadFile(path)
	mustV1(t, err)
	for _, secret := range []string{token, cursor, j["refresh_token"].(string), before["refresh_token"].(string), before["access_token"].(string)} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatal("plaintext in snapshot")
		}
	}
	p.post(200, "client-web/revoke", url.Values{"device_id": {j["device_id"].(string)}})
	p.stop()
	store, err := db.Open(t.Context(), path)
	mustV1(t, err)
	defer store.Close()
	reset, err := os.ReadFile("../clientapi/reset-after-restore.sql")
	mustV1(t, err)
	for _, want := range []int{1, 0} {
		for _, table := range []string{"client_grants", "client_used_refresh", "client_cursors"} {
			var n int
			mustV1(t, store.DB().QueryRow("SELECT count(*) FROM "+table).Scan(&n))
			if n != want {
				t.Fatalf("%s count=%d want=%d", table, n, want)
			}
		}
		if want == 1 {
			_, err = store.DB().Exec(string(reset))
			mustV1(t, err)
		}
	}
	mustV1(t, store.Close())
	p = openPilot(t, restored, p.now, false, false, false)
	p.get(401, "api/v1/accounts", token)
	p.post(400, "oauth/token", refreshForm(j))
	p.get(410, "api/v1/changes?cursor="+cursor, p.grant("mail.read")["access_token"].(string))
}

func TestClientV1RotationRollback(t *testing.T) {
	p := newPilot(t, false)
	j := p.grant("mail.read")
	_, err := p.store.DB().Exec(`CREATE TEMP TRIGGER fail_rotation BEFORE INSERT ON client_used_refresh
 BEGIN SELECT RAISE(ABORT,'synthetic rotation failure'); END;`)
	mustV1(t, err)
	p.post(500, "oauth/token", refreshForm(j))
	p = p.restart()
	p.get(200, "api/v1/accounts", j["access_token"].(string))
	p.post(200, "oauth/token", refreshForm(j))
}
