package clientapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
)

type cursor struct {
	device, account, query string
	until                  time.Time
	seq                    int64
	items                  []J
}

func (c *call) saveSync(seq int64) (string, error) {
	id := random(24)
	_, err := c.tx.Exec("INSERT INTO client_cursors(hash,device,account,seq,expires) VALUES(?,?,?,?,?)", digest(id), c.ID, c.Account, seq, c.now().Add(time.Hour).UnixNano())
	return id, err
}
func (c *call) changes(id string) (int, any) {
	var seq int64
	err := c.tx.QueryRow("SELECT seq FROM client_cursors WHERE hash=? AND device=? AND account=? AND expires>?", digest(id), c.ID, c.Account, c.now().UnixNano()).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 410, nil
	}
	if err != nil {
		return 500, nil
	}
	rows, e := c.tx.Query("SELECT seq,kind,object,version FROM client_events WHERE account=? AND seq>? ORDER BY seq LIMIT 201", c.Account, seq)
	if e != nil {
		return 500, nil
	}
	defer rows.Close()
	items := []J{}
	more := false
	for rows.Next() {
		if len(items) == 200 {
			more = true
			break
		}
		var kind, obj string
		var v int
		if rows.Scan(&seq, &kind, &obj, &v) != nil {
			return 500, nil
		}
		items = append(items, J{"event_id": digest(c.Account + ":" + strconv.FormatInt(seq, 10)), "type": kind, "id": obj, "version": v})
	}
	if rows.Err() != nil {
		return 500, nil
	}
	if rows.Close() != nil {
		return 500, nil
	}
	next, err := c.saveSync(seq)
	if err != nil {
		return 500, nil
	}
	return 200, J{"events": items, "next_cursor": next, "has_more": more}
}
func (c *call) snapshot(q url.Values) (int, any) {
	if q.Get("account_id") != c.Account {
		return 400, nil
	}
	page := q.Get("page")
	q.Del("page")
	limit := 50
	if q.Has("limit") {
		n, e := strconv.Atoi(q.Get("limit"))
		if e != nil || n < 1 || n > 200 {
			return 400, nil
		}
		limit = n
	}
	key := digest(q.Encode())
	q.Del("limit")
	q.Del("account_id")
	for k := range q {
		switch k {
		case "after", "before":
			if _, e := time.Parse(time.RFC3339Nano, q.Get(k)); e != nil {
				return 400, nil
			}
		case "unread", "starred":
			if q.Get(k) != "true" && q.Get(k) != "false" {
				return 400, nil
			}
		case "folder_id", "q":
		default:
			return 400, nil
		}
	}
	cur := cursor{device: c.ID, account: c.Account, query: key, items: []J{}}
	if page != "" {
		prev, ok := c.pages[digest(page)]
		if !ok || prev.query != key || prev.device != c.ID || prev.account != c.Account {
			return 410, nil
		}
		cur = prev
	} else {
		if p := c.cfg.Personal; p != nil && p.Inbox != nil && q.Get("folder_id") == "inbox" {
			var err error
			c.inbox, err = p.Inbox(c.r.Context())
			if err != nil || c.inbox == nil {
				return 500, nil
			}
		}
		// Freeze both row values and high-water mark in the same SQLite snapshot.
		if c.tx.QueryRow("SELECT coalesce(max(seq),0) FROM client_events WHERE account=?", c.Account).Scan(&cur.seq) != nil {
			return 500, nil
		}
		ids := c.order
		if c.view == nil {
			rows, e := c.tx.Query("SELECT id FROM messages WHERE account_id=? ORDER BY received_at DESC,id DESC", c.Account)
			if e != nil {
				return 500, nil
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if rows.Scan(&id) != nil {
					return 500, nil
				}
				ids = append(ids, id)
			}
			if rows.Err() != nil || rows.Close() != nil {
				return 500, nil
			}
		}
		after, _ := time.Parse(time.RFC3339Nano, q.Get("after"))
		before, _ := time.Parse(time.RFC3339Nano, q.Get("before"))
		for _, id := range ids {
			m, e := c.getMessage(id)
			if e != nil {
				return 500, nil
			}
			if q.Has("after") && m.ReceivedAt.Before(after) || q.Has("before") && !m.ReceivedAt.Before(before) || q.Has("unread") && (q.Get("unread") == "true") == m.IsRead || q.Has("starred") && (q.Get("starred") == "true") != m.IsStarred {
				continue
			}
			if q.Has("q") && !strings.Contains(strings.ToLower(m.Subject+" "+m.FromText+" "+m.FromJSON+" "+m.TextBody+" "+m.HTMLBody), strings.ToLower(q.Get("q"))) {
				continue
			}
			j := c.summary(m)
			if j == nil {
				return 500, nil
			}
			if q.Has("folder_id") && !slices.Contains(j["folder_ids"].([]string), q.Get("folder_id")) {
				continue
			}
			cur.items = append(cur.items, j)
		}

	}
	out := J{"next_page": nil, "sync_cursor": nil, "items": cur.items[:min(limit, len(cur.items))]}
	if len(cur.items) > limit {
		cur.items = cur.items[limit:]
		id := random(24)
		cur.until = c.now().Add(time.Hour)
		c.pages[digest(id)] = cur
		out["next_page"] = id
	} else if len(q) == 0 {
		next, err := c.saveSync(cur.seq)
		if err != nil {
			return 500, nil
		}
		out["sync_cursor"] = next
	}
	return 200, out
}
func addresses(raw string) []string {
	var a []mimeparse.Address
	json.Unmarshal([]byte(raw), &a)
	items := []string{}
	for _, v := range a {
		items = append(items, v.Address)
	}
	return items
}
func (c *call) summary(m *db.Message) J {
	if m.AccountID != c.Account {
		return nil
	}
	var v int
	if c.tx.QueryRow("SELECT coalesce(max(version),1) FROM client_events WHERE account=? AND object=? AND kind LIKE 'message.%'", c.Account, m.ID).Scan(&v) != nil {
		return nil
	}
	folders := []string{}
	if m.IsSent {
		folders = append(folders, "sent")
	}
	inbox := !m.IsSent && m.InboxActive
	if c.inbox != nil {
		// The ordinary API projects only the first sender and trimmed text.
		// Never offer that projection as evidence if it lost information.
		receipt, ok := c.inbox[m.ContentSHA256]
		senders := addresses(m.FromJSON)
		inbox = ok && !m.IsSent && len(senders) == 1 && senders[0] == c.cfg.Personal.Address &&
			receipt.Subject == m.Subject && receipt.Text == strings.ReplaceAll(m.TextBody, "\r\n", "\n")
	}
	if inbox {
		folders = append(folders, "inbox")
	}
	rows, e := c.tx.Query("SELECT f.id FROM client_members b JOIN client_folders f ON b.folder=f.id WHERE message=? AND f.account=? ORDER BY f.id", m.ID, c.Account)
	if e != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			return nil
		}
		folders = append(folders, id)
	}
	if rows.Err() != nil {
		return nil
	}
	archive, remote := "stored", "unknown"
	if m.State == db.StateDiscovered || m.State == db.StateFetchedTemp {
		archive = "pending"
	}
	if m.State == db.StateRemoteRemoved {
		remote = "removed"
	} else if m.IMAPUID > 0 && m.State != db.StateRemoteRemoveFailed {
		remote = "present"
	}
	from := "unknown@example.invalid"
	if a := addresses(m.FromJSON); len(a) > 0 {
		from = a[0]
	}
	thread := m.ThreadID
	if !validID.MatchString(thread) {
		thread = digest(c.Account + ":" + m.ThreadID + ":" + m.MessageIDHeader)
	}
	return J{"id": m.ID, "account_id": c.Account, "thread_id": thread, "version": v, "from": from, "subject": m.Subject, "received_at": m.ReceivedAt.UTC(), "read": m.IsRead, "starred": m.IsStarred, "folder_ids": folders, "archive_state": archive, "remote_state": remote}
}
func (c *call) getMessage(id string) (*db.Message, error) {
	if c.view != nil {
		if m := c.view[id]; m != nil {
			return m, nil
		}
		return nil, db.ErrNotFound
	}
	return db.GetMessageByID(c.r.Context(), c.tx, id)
}
func (c *call) message(p []string) (int, any) {
	m, e := c.getMessage(p[1])
	if e != nil || m.AccountID != c.Account {
		return 404, nil
	}
	if len(p) == 2 {
		j := c.summary(m)
		if j == nil {
			return 500, nil
		}
		atts := c.attachments
		if c.view == nil {
			atts, e = db.ListAttachmentsByMessage(c.r.Context(), c.tx, m.ID)
		}
		if e != nil {
			return 500, nil
		}
		items := []J{}
		for _, a := range atts {
			items = append(items, J{"id": a.ID, "name": a.Filename, "media_type": a.ContentType, "size": a.Size, "content_id": a.ContentID})
		}
		j["attachments"] = items
		j["to"] = addresses(m.ToJSON)
		j["cc"] = addresses(m.CCJSON)
		j["text"] = m.TextBody
		j["html"] = m.HTMLBody
		return 200, j
	}
	if !c.can("mail.attachments") {
		return 403, nil
	}
	if !(len(p) == 3 && p[2] == "raw" || len(p) == 4 && p[2] == "attachments") {
		return 404, nil
	}
	if c.files.VerifyArchive(m.ArchiveRelPath, m.ContentSHA256, m.RawSize) != nil {
		return 500, nil
	}
	f, e := c.files.OpenArchive(m.ArchiveRelPath)
	if e != nil {
		return 500, nil
	}
	defer f.Close()
	if len(p) == 3 {
		b, e := io.ReadAll(f)
		if e != nil {
			return 500, nil
		}
		return 200, binary{"message/rfc822", b}
	}
	a, e := db.GetAttachmentByID(c.r.Context(), c.tx, m.ID, p[3])
	if e != nil {
		return 404, nil
	}
	var buf bytes.Buffer
	if _, e = mimeparse.ExtractPart(f, a.PartID, &buf); e != nil {
		return 500, nil
	}
	ct, _, e := mime.ParseMediaType(a.ContentType)
	if e != nil {
		ct = "application/octet-stream"
	}
	return 200, binary{ct, buf.Bytes()}
}
