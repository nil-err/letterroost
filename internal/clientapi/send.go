package clientapi

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/smtpsend"
	"github.com/nil-err/letterroost/internal/storage"
	"html/template"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/db"
)

func (c *call) draft(id string) J {
	var b []byte
	var d J
	if c.tx.QueryRow("SELECT data FROM client_drafts WHERE account=? AND id=?", c.Account, id).Scan(&b) != nil || json.Unmarshal(b, &d) != nil {
		return nil
	}
	d["version"] = int(d["version"].(float64))
	return d
}
func (c *call) identity(d J) string {
	id, _ := d["identity_id"].(string)
	identity, e := db.GetIdentityByID(c.r.Context(), c.tx, c.Account, id)
	if e != nil {
		return ""
	}
	return identity.Email
}
func (c *call) validDraft(d J) bool {
	subject, ok := d["subject"].(string)
	if !ok || strings.ContainsAny(subject, "\r\n\x00") {
		return false
	}
	if _, ok = d["text"].(string); !ok {
		return false
	}
	for _, k := range []string{"to", "cc", "bcc"} {
		list, ok := d[k].([]any)
		if !ok {
			return false
		}
		for _, v := range list {
			addr, ok := v.(string)
			if !ok || strings.ContainsAny(addr, "\r\n\x00") {
				return false
			}
			parsed, e := mail.ParseAddress(addr)
			if e != nil || parsed.Address != addr {
				return false
			}
		}
	}
	if c.identity(d) == "" {
		return false
	}
	if c.cfg.Personal != nil {
		return c.personalDraft(d)
	}
	source, hasSource := d["source_message_id"]
	mode, hasMode := d["mode"]
	if hasSource != hasMode {
		return false
	}
	if hasSource {
		id, _ := source.(string)
		m, e := db.GetMessageByID(c.r.Context(), c.tx, id)
		if e != nil || m.AccountID != c.Account || mode != "reply" && mode != "reply_all" && mode != "forward" {
			return false
		}
	}
	return true
}
func (c *call) saveDraft(d J) error {
	b, e := json.Marshal(d)
	if e != nil {
		return e
	}
	_, e = c.tx.Exec("INSERT INTO client_drafts VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data WHERE account=excluded.account", d["id"], c.Account, b)
	return e
}
func (c *call) compose(p []string) (int, any) {
	d := J{"id": random(16), "version": 1, "state": "draft", "attachments": []any{}}
	status := 201
	if len(p) > 1 {
		d = c.draft(p[1])
		if d == nil {
			return 404, nil
		}
		if d["version"] != c.version {
			return 412, nil
		}
		if len(p) == 3 && p[2] == "send" {
			return c.send(d)
		}
		if d["state"] != "draft" {
			return 409, nil
		}
		d["version"] = c.version + 1
		status = 200
	}
	if len(p) == 3 {
		id := random(16)
		c.data["id"] = id
		d["attachments"] = append(d["attachments"].([]any), c.data)
		if !c.validDraft(d) {
			return 400, nil
		}
		if _, e := c.tx.Exec("INSERT INTO client_files VALUES(?,?,?)", id, p[1], c.file); e != nil || c.saveDraft(d) != nil {
			return 500, nil
		}
		return 201, J{"id": id, "version": d["version"]}
	}
	if len(c.data) == 0 {
		return 400, nil
	}
	for k, v := range c.data {
		switch k {
		case "account_id", "mode", "source_message_id":
			if len(p) > 1 {
				return 400, nil
			}
		case "identity_id", "subject", "text", "to", "cc", "bcc":
		default:
			return 400, nil
		}
		d[k] = v
	}
	if d["account_id"] != c.Account || !c.validDraft(d) {
		return 400, nil
	}
	if c.saveDraft(d) != nil {
		return 500, nil
	}
	return status, d
}
func (c *call) lookup(where string, args ...any) (int, any) {
	var id, draft, state string
	var v int
	if c.tx.QueryRow("SELECT id,draft,version,state FROM client_sends WHERE account=? AND "+where, append([]any{c.Account}, args...)...).Scan(&id, &draft, &v, &state) != nil {
		return 404, nil
	}
	return 200, J{"id": id, "draft_id": draft, "version": v, "state": state}
}
func (c *call) approval(d J) string {
	b, _ := json.Marshal([]any{c.ID, c.Account, c.identity(d), d})
	return digest(string(b))
}

var sendPage = template.Must(template.New("send").Parse(`<!doctype html><meta charset=utf-8><title>信巢 · LetterRoost</title><a download href="../source.tar.gz">源码 / Source · AGPL-3.0-only</a>
<h1>{{if .personal}}真实发送至本人 / Deliver to self{{else}}模拟发送 / Simulated delivery{{end}}</h1><p>{{.client}} · {{.device}} · {{.from}}</p>
<p>To {{.draft.to}} · Cc {{.draft.cc}} · Bcc {{.draft.bcc}}</p>
<h2>{{.draft.subject}}</h2><pre>{{.draft.text}}</pre>
{{range .draft.attachments}}<p>{{.name}} · {{.size}} B</p>{{end}}
<form method="post" action="send"><input type="hidden" name="device_id" value="{{.device}}">
<input type="hidden" name="draft_id" value="{{.draft.id}}"><input type="hidden" name="proof" value="{{.proof}}">
<button name="decision" value="allow">确认{{if .personal}}真实{{else}}模拟{{end}}发送版本 {{.draft.version}} / Confirm</button></form>`))

func (s *Server) confirm(w http.ResponseWriter, r *http.Request, q url.Values, session string) {
	g := new(grant)
	var scope string
	err := s.db.QueryRow("SELECT id,account,scopes FROM client_grants WHERE registration=? AND id=?", s.registration, q.Get("device_id")).Scan(&g.ID, &g.Account, &scope)
	g.Scopes = strings.Fields(scope)
	if err != nil || !g.can("mail.send") || !s.allowed(g.Account) {
		fail(w, 403)
		return
	}
	tx, e := s.db.BeginTx(r.Context(), nil)
	if e != nil {
		fail(w, 500)
		return
	}
	defer tx.Rollback()
	c := call{Server: s, grant: g, r: r, tx: tx}
	d := c.draft(q.Get("draft_id"))
	if d == nil || d["state"] != "draft" || !c.validDraft(d) {
		fail(w, 409)
		return
	}
	key := c.approval(d)
	proof := digest(s.proofNonce + session + key)
	if r.Method == "GET" {
		render(w, sendPage, J{"personal": s.cfg.Personal != nil, "draft": d, "from": c.identity(d), "device": g.ID, "client": s.cfg.ClientName, "proof": proof})
		return
	}
	if !unique(q) || q.Get("decision") != "allow" || q.Get("proof") != proof {
		fail(w, 403)
		return
	}
	s.approvals[key] = s.now().Add(time.Minute)
	respond(w, 200, J{"confirmed": true})
}
func (c *call) send(d J) (int, any) {
	if len(c.data) != 0 {
		return 400, nil
	}
	if status, item := c.lookup("draft=? AND version=?", d["id"], c.version); status == 200 {
		return 202, item
	}
	if d["state"] != "draft" || !c.validDraft(d) {
		return 409, nil
	}
	if !slices.ContainsFunc([]string{"to", "cc", "bcc"}, func(k string) bool { return len(d[k].([]any)) > 0 }) {
		return 400, nil
	}
	key := c.approval(d)
	if !c.now().Before(c.approvals[key]) {
		return 403, nil
	}
	delete(c.approvals, key)
	id := random(16)
	if _, e := c.tx.Exec("INSERT INTO client_sends VALUES(?,?,?,?,'queued')", id, c.Account, d["id"], c.version); e != nil {
		return 500, nil
	}
	d["state"] = "locked"
	if c.saveDraft(d) != nil {
		return 500, nil
	}
	msg, e := c.composeMessage(d)
	if e != nil {
		return 400, nil
	}
	c.delivery = &simulation{id, d, msg}
	return 202, J{"id": id, "draft_id": d["id"], "version": c.version, "state": "queued"}
}

type simulation struct {
	id      string
	draft   J
	message *smtpsend.ComposedMessage
}

func (c *call) composeMessage(d J) (*smtpsend.ComposedMessage, error) {
	addresses := func(k string) []mimeparse.Address {
		var out []mimeparse.Address
		for _, v := range d[k].([]any) {
			out = append(out, mimeparse.Address{Address: v.(string)})
		}
		return out
	}
	input := smtpsend.ComposeInput{From: mimeparse.Address{Address: c.identity(d)}, To: addresses("to"), Cc: addresses("cc"), Bcc: addresses("bcc"), Subject: d["subject"].(string), TextBody: d["text"].(string), Date: c.now()}
	if d["mode"] == "reply" || d["mode"] == "reply_all" {
		source, e := db.GetMessageByID(c.r.Context(), c.tx, d["source_message_id"].(string))
		if e != nil {
			return nil, e
		}
		input.InReplyTo = source.MessageIDHeader
	}
	for _, v := range d["attachments"].([]any) {
		file := v.(J)
		var b []byte
		if e := c.tx.QueryRow("SELECT data FROM client_files WHERE draft=? AND id=?", d["id"], file["id"]).Scan(&b); e != nil {
			return nil, e
		}
		input.Attachments = append(input.Attachments, smtpsend.AttachmentPayload{Filename: file["name"].(string), ContentType: file["media_type"].(string), Data: b})
	}
	return smtpsend.ComposeMIME(input)
}

// finish runs only after the unique operation and draft lock commit. There is
// no retry path, including after an ambiguous SMTP response or restart.
func (c *call) finish() error {
	job := c.delivery
	if _, e := c.db.Exec("UPDATE client_sends SET state='sending' WHERE id=?", job.id); e != nil {
		return e
	}
	state := "unknown"
	if p := c.cfg.Personal; p != nil {
		msg := job.message
		if p.Send != nil && c.allowed(c.Account) && msg.EnvelopeFrom == p.Address && slices.Equal(msg.RcptTo, []string{p.Address}) && len(msg.BCC) == 0 && p.Send(c.r.Context(), msg) == nil {
			state = "sent"
			job.draft["state"] = "sent"
		}
	} else if !c.cfg.UnknownDelivery && c.allowed(c.Account) {
		bcc, _ := json.Marshal(job.message.BCC)
		_, e := c.archive.IngestLocal(context.WithoutCancel(c.r.Context()), archive.IngestRequest{
			AccountID: c.Account, Raw: bytes.NewReader(job.message.Raw), Category: storage.CategorySent, IsSent: true, IsRead: true,
			SkipWebhook: true, SkipTriage: true, BCCOverrideJSON: string(bcc)})
		if e == nil {
			state = "sent"
			job.draft["state"] = "sent"
		}
	}
	tx, e := c.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	c.tx = tx
	if _, e = tx.Exec("UPDATE client_sends SET state=? WHERE id=?", state, job.id); e != nil {
		return e
	}
	if e = c.saveDraft(job.draft); e != nil {
		return e
	}
	return tx.Commit()
}
