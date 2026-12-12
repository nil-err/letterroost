package clientapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/smtpsend"
)

const (
	IOSClient   = "letterroost-ios"
	IOSCallback = "letterroost-ios://oauth/callback"
)

// PersonalReceipt is decoded from one independently observed self-mail UID.
// It is request-local and never serialized or stored in the state database.
type PersonalReceipt struct {
	Subject, Text string
}

// Personal is installed only by the isolated listener. The source and its
// credentials never enter the writable grant/draft database.
type Personal struct {
	Source  *db.Store
	Address string
	Check   func(context.Context) error
	Inbox   func(context.Context) (map[string]PersonalReceipt, error)
	Send    func(context.Context, *smtpsend.ComposedMessage) error
}

var gmailAddress = regexp.MustCompile(`^[a-z0-9]+([.][a-z0-9]+)*@gmail\.com$`)

// PersonalAddress accepts only the canonical mailbox, with no display name or plus tag.
func PersonalAddress(address string) bool { return gmailAddress.MatchString(address) }

func (p *Personal) valid(c Config) bool {
	return c.ClientID == IOSClient && c.RedirectURI == IOSCallback &&
		len(c.Accounts) == 1 && validID.MatchString(c.Accounts[0]) &&
		p.Source != nil && p.Source.ReadOnly() && p.Check != nil &&
		(p.Send == nil || p.Inbox != nil) && PersonalAddress(p.Address)
}
func (p *Personal) permits(scope string) bool {
	return scope == "mail.read" || p.Send != nil && (scope == "mail.draft" || scope == "mail.send")
}

func (c *call) personalDraft(d J) bool {
	p := c.cfg.Personal
	to := d["to"].([]any)
	files, ok := d["attachments"].([]any)
	_, mode := d["mode"]
	_, source := d["source_message_id"]
	return p.Send != nil && d["account_id"] == c.Account && d["identity_id"] == "self" && c.identity(d) == p.Address &&
		len(to) == 1 && to[0] == p.Address && len(d["cc"].([]any)) == 0 && len(d["bcc"].([]any)) == 0 &&
		ok && len(files) == 0 && !mode && !source
}

// Build a bounded view in one read transaction. State stores only IDs and
// fingerprints, never the original mail. No triggers on the source database.
func (c *call) personalView(parts []string) error {
	ctx := c.r.Context()
	tx, err := c.cfg.Personal.Source.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT m.id FROM messages m JOIN accounts a ON m.account_id=a.id
 WHERE a.id=? AND a.email=? AND a.sensitivity='personal' AND a.sync_status NOT IN ('disabled','auth_error')
 AND m.remote_binding_gen=a.remote_binding_gen ORDER BY m.received_at DESC,m.id DESC LIMIT 50`, c.Account, c.cfg.Personal.Address)
	if err != nil {
		return err
	}
	defer rows.Close()
	c.view = map[string]*db.Message{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return err
		}
		m, e := db.GetMessageByID(ctx, tx, id)
		if e != nil || m.AccountID != c.Account {
			return errors.New("invalid source")
		}
		c.view[id] = m
		c.order = append(c.order, id)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	if len(parts) == 2 && parts[0] == "messages" && c.view[parts[1]] != nil {
		c.attachments, err = db.ListAttachmentsByMessage(ctx, tx, parts[1])
		if err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	prev, err := c.tx.Query("SELECT id,hash FROM personal_view")
	if err != nil {
		return err
	}
	defer prev.Close()
	old := map[string]string{}
	for prev.Next() {
		var id, hash string
		if err = prev.Scan(&id, &hash); err != nil {
			return err
		}
		old[id] = hash
	}
	if err = prev.Err(); err != nil {
		return err
	}
	if err = prev.Close(); err != nil {
		return err
	}
	event := func(id, kind string) error {
		_, err := c.tx.Exec("INSERT INTO client_events(account,kind,object,version) SELECT ?,?,?,coalesce(max(version),0)+1 FROM client_events WHERE account=? AND object=?", c.Account, kind, id, c.Account, id)
		return err
	}
	for _, id := range c.order {
		b, e := json.Marshal(c.view[id])
		if e != nil {
			return e
		}
		hash := digest(string(b))
		if hash != old[id] {
			if _, err = c.tx.Exec("INSERT OR REPLACE INTO personal_view VALUES(?,?)", id, hash); err != nil {
				return err
			}
			if err = event(id, "message.upsert"); err != nil {
				return err
			}
		}
		delete(old, id)
	}
	for id := range old {
		if _, err = c.tx.Exec("DELETE FROM personal_view WHERE id=?", id); err != nil {
			return err
		}
		if err = event(id, "message.remove"); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) personalAllowed(ctx context.Context) bool {
	return s.cfg.Personal == nil || s.cfg.Personal.Check(ctx) == nil
}

func (s *Server) personalGrant(g *grant) bool {
	if s.cfg.Personal == nil {
		return true
	}
	for _, scope := range g.Scopes {
		if !s.cfg.Personal.permits(scope) {
			return false
		}
	}
	return true
}
