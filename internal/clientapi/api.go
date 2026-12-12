package clientapi

import (
	"bytes"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/db"
)

//go:embed schema.sql
var schema string

var versionPattern = regexp.MustCompile(`^"[1-9][0-9]*"$`)

type call struct {
	*Server
	*grant
	r           *http.Request
	tx          *sql.Tx
	account     *db.Account
	data        J
	file        []byte
	version     int
	delivery    *simulation
	inbox       map[string]PersonalReceipt
	view        map[string]*db.Message
	order       []string
	attachments []*db.Attachment
}
type binary struct {
	media string
	data  []byte
}

func (s *Server) api(w http.ResponseWriter, r *http.Request, body []byte) {
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") {
		fail(w, 401)
		return
	}
	h := digest(auth[0][7:])
	tx, e := s.db.BeginTx(r.Context(), nil)
	if e != nil {
		fail(w, 500)
		return
	}
	defer tx.Rollback()
	g := new(grant)
	var scope string
	now := s.now().UnixNano()
	e = tx.QueryRow(`UPDATE client_grants SET last_access=? WHERE registration=? AND access_hash=?
 AND access_until>? AND idle_until>? AND hard_until>? RETURNING id,account,scopes`, now, s.registration, h, now, now, now).Scan(&g.ID, &g.Account, &scope)
	if errors.Is(e, sql.ErrNoRows) {
		fail(w, 401)
		return
	}
	if e != nil {
		fail(w, 500)
		return
	}
	g.Scopes = strings.Fields(scope)
	if !slices.Contains(s.cfg.Accounts, g.Account) || !g.can("mail.read") || !s.personalGrant(g) || !s.personalAllowed(r.Context()) {
		fail(w, 403)
		return
	}
	a, e := db.GetAccountByID(r.Context(), tx, g.Account)
	if e != nil || a.Sensitivity != db.SensitivityPersonal || a.SyncStatus == "disabled" {
		fail(w, 403)
		return
	}

	c := call{Server: s, grant: g, r: r, tx: tx, account: a}
	p := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	for _, v := range p {
		if !validID.MatchString(v) {
			fail(w, 404)
			return
		}
	}
	if s.cfg.Personal != nil {
		if q := r.URL.Query(); q.Has("account_id") && q.Get("account_id") != g.Account {
			fail(w, 403)
			return
		}
		if r.Method == "GET" && (p[0] == "messages" || p[0] == "changes") {
			if c.personalView(p) != nil {
				fail(w, 500)
				return
			}
		}
	}
	var status int
	var result any
	if r.Method == "GET" {
		status, result = c.read(p)
	} else {
		status, result = c.write(p, body)
	}
	if status >= 400 {
		fail(w, status)
		return
	}
	if tx.Commit() != nil {
		fail(w, 500)
		return
	}
	if c.delivery != nil && c.finish() != nil {
		fail(w, 500)
		return
	}
	if b, ok := result.(binary); ok {
		w.Header().Set("Content-Type", b.media)
		w.Header().Set("Content-Disposition", "attachment")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Write(b.data)
		return
	}
	respond(w, status, result)
}
func (c *call) read(p []string) (int, any) {
	q := c.r.URL.Query()
	if q.Has("account_id") && q.Get("account_id") != c.Account {
		return 403, nil
	}
	switch p[0] {
	case "accounts":
		if len(p) != 1 {
			break
		}
		ids, e := db.ListIdentitiesByAccount(c.r.Context(), c.tx, c.Account)
		if e != nil {
			return 500, nil
		}
		items := []J{}
		for _, id := range ids {
			if c.cfg.Personal != nil && id.Email != c.cfg.Personal.Address {
				continue
			}
			items = append(items, J{"id": id.ID, "address": id.Email, "can_send": c.can("mail.send")})
		}
		return 200, J{"items": []J{{"id": c.Account, "label": c.account.Name, "identities": items, "scopes": c.Scopes}}}
	case "messages":
		if len(p) == 1 {
			return c.snapshot(q)
		}
		return c.message(p)
	case "changes":
		if len(p) == 1 {
			return c.changes(q.Get("cursor"))
		}
	case "folders":
		if len(p) == 1 && q.Has("account_id") {
			return c.folders()
		}
	case "drafts":
		if !c.can("mail.draft") {
			return 403, nil
		}
		if len(p) == 2 {
			d := c.draft(p[1])
			if d == nil {
				return 404, nil
			}
			return 200, d
		}
	case "sends":
		if !c.can("mail.send") {
			return 403, nil
		}
		if len(p) == 2 {
			return c.lookup("id=?", p[1])
		}
		if len(p) == 1 {
			return c.lookup("draft=? AND version=?", q.Get("draft_id"), q.Get("version"))
		}
	}
	return 404, nil
}
func (c *call) write(p []string, body []byte) (int, any) {
	method := c.r.Method
	op := method + " " + p[0]
	if len(p) > 2 {
		op += "/" + p[2]
	}
	scope := ""
	switch {
	case op == "PATCH messages/flags" && len(p) == 3:
		scope = "mail.modify"
	case op == "POST folders" && len(p) == 1, op == "PATCH folders" && len(p) == 2, (op == "PUT messages/folders" || op == "DELETE messages/folders") && len(p) == 4:
		scope = "mail.organize"
	case op == "POST drafts" && len(p) == 1, op == "PATCH drafts" && len(p) == 2, op == "POST drafts/attachments" && len(p) == 3:
		scope = "mail.draft"
	case op == "POST drafts/send" && len(p) == 3:
		scope = "mail.send"
	default:
		return 404, nil
	}
	if !c.can(scope) || c.cfg.Personal != nil && (op == "POST drafts/attachments" || c.r.URL.RawQuery != "") {
		return 403, nil
	}
	key := c.r.Header.Get("Idempotency-Key")
	if !validID.MatchString(key) || len(key) > 128 || len(c.r.Header.Values("Idempotency-Key")) != 1 {
		return 400, nil
	}
	match := c.r.Header.Get("If-Match")
	if len(p) > 1 {
		if !versionPattern.MatchString(match) || len(c.r.Header.Values("If-Match")) != 1 {
			return 400, nil
		}
		n, e := strconv.Atoi(strings.Trim(match, "\""))
		if e != nil {
			return 400, nil
		}
		c.version = n
	}
	ct, params, _ := mime.ParseMediaType(c.r.Header.Get("Content-Type"))
	if op == "POST drafts/attachments" {
		if ct != "multipart/form-data" || params["boundary"] == "" {
			return 400, nil
		}
		rd := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		part, e := rd.NextPart()
		if e != nil || part.FormName() != "file" || part.FileName() == "" {
			return 400, nil
		}
		c.file, e = io.ReadAll(part)
		if e != nil {
			return 400, nil
		}
		if len(c.file) > maxFile {
			return 413, nil
		}
		if _, e = rd.NextPart(); e != io.EOF {
			return 400, nil
		}
		c.data = J{"name": part.FileName(), "media_type": http.DetectContentType(c.file), "size": len(c.file), "content_id": nil}
	} else if len(p) == 4 {
		if len(body) != 0 {
			return 400, nil
		}
	} else if ct != "application/json" || json.Unmarshal(body, &c.data) != nil || c.data == nil {
		return 400, nil
	}
	if a, ok := c.data["account_id"]; ok && a != c.Account {
		return 403, nil
	}
	canonical, _ := json.Marshal([]any{p, match, c.data, digest(string(c.file))})
	hash := digest(string(canonical))
	var old string
	var status int
	var saved json.RawMessage
	e := c.tx.QueryRow("SELECT hash,status,result FROM client_replay WHERE device=? AND account=? AND op=? AND key=? AND expires>?", c.ID, c.Account, op, key, c.now().Unix()).Scan(&old, &status, &saved)
	if e == nil {
		if old != hash {
			return 409, nil
		}
		// Recheck target ownership before replaying a result that contains mail.
		if p[0] == "messages" {
			var account string
			if c.tx.QueryRow("SELECT account_id FROM messages WHERE id=?", p[1]).Scan(&account) != nil || account != c.Account {
				return 404, nil
			}
		}
		if p[0] == "drafts" {
			var savedDraft J
			if json.Unmarshal(saved, &savedDraft) != nil {
				return 500, nil
			}
			id, _ := savedDraft["id"].(string)
			if len(p) > 1 {
				id = p[1]
			}
			if d := c.draft(id); d == nil || !c.validDraft(d) {
				return 403, nil
			}
		}
		return status, saved
	}
	if e != sql.ErrNoRows {
		return 500, nil
	}
	var result any
	switch scope {
	case "mail.modify", "mail.organize":
		status, result = c.organize(p)
	default:
		status, result = c.compose(p)
	}
	if status >= 400 {
		return status, nil
	}
	b, e := json.Marshal(result)
	if e != nil {
		return 500, nil
	}
	_, e = c.tx.Exec("INSERT OR REPLACE INTO client_replay VALUES(?,?,?,?,?,?,?,?)", c.ID, c.Account, op, key, hash, status, b, c.now().Add(24*time.Hour).Unix())
	if e != nil {
		return 500, nil
	}
	return status, result
}
