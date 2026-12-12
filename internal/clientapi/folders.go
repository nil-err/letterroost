package clientapi

import (
	"github.com/nil-err/letterroost/internal/db"
	"strings"
)

func (c *call) folder(id, name string, parent any, version int, kind string) J {
	return J{"id": id, "name": name, "parent_id": parent, "version": version, "kind": kind, "account_id": c.Account}
}
func (c *call) folders() (int, any) {
	items := []J{c.folder("inbox", "Inbox", nil, 1, "system"), c.folder("sent", "Sent", nil, 1, "system")}
	rows, e := c.tx.Query("SELECT id,name,parent,version FROM client_folders WHERE account=? ORDER BY id", c.Account)
	if e != nil {
		return 500, nil
	}
	defer rows.Close()
	for rows.Next() {
		var id, n string
		var parent any
		var version int
		if rows.Scan(&id, &n, &parent, &version) != nil {
			return 500, nil
		}
		items = append(items, c.folder(id, n, parent, version, "collection"))
	}
	if rows.Err() != nil {
		return 500, nil
	}
	return 200, J{"items": items}
}
func (c *call) hasFolder(id any) bool {
	s, ok := id.(string)
	var n int
	return ok && c.tx.QueryRow("SELECT count(*) FROM client_folders WHERE id=? AND account=?", s, c.Account).Scan(&n) == nil && n == 1
}
func (c *call) organize(p []string) (int, any) {
	if p[0] == "folders" {
		name, _ := c.data["name"].(string)
		if strings.TrimSpace(name) == "" {
			return 400, nil
		}
		id, parent, v, status := random(16), c.data["parent_id"], 1, 201
		if len(p) == 1 {
			if c.data["account_id"] != c.Account {
				return 400, nil
			}
			if parent != nil && !c.hasFolder(parent) {
				return 404, nil
			}
			if _, e := c.tx.Exec("INSERT INTO client_folders VALUES(?,?,?,?,1)", id, c.Account, name, parent); e != nil {
				return 500, nil
			}
		} else {
			if len(c.data) != 1 {
				return 400, nil
			}
			id = p[1]
			status = 200
			if c.tx.QueryRow("SELECT parent,version FROM client_folders WHERE account=? AND id=?", c.Account, id).Scan(&parent, &v) != nil {
				return 404, nil
			}
			if v != c.version {
				return 412, nil
			}
			v++
			if _, e := c.tx.Exec("UPDATE client_folders SET name=?,version=? WHERE id=?", name, v, id); e != nil {
				return 500, nil
			}
		}
		if _, e := c.tx.Exec("INSERT INTO client_events(account,kind,object,version) VALUES(?,'folder.upsert',?,?)", c.Account, id, v); e != nil {
			return 500, nil
		}
		return status, c.folder(id, name, parent, v, "collection")
	}
	m, e := db.GetMessageByID(c.r.Context(), c.tx, p[1])
	if e != nil || m.AccountID != c.Account {
		return 404, nil
	}
	j := c.summary(m)
	if j == nil {
		return 500, nil
	}
	if j["version"] != c.version {
		return 412, nil
	}
	if len(p) == 4 {
		if !c.hasFolder(p[3]) {
			return 404, nil
		}
		sql := "INSERT OR IGNORE INTO client_members VALUES(?,?)"
		if c.r.Method == "DELETE" {
			sql = "DELETE FROM client_members WHERE message=? AND folder=?"
		}
		if _, e := c.tx.Exec(sql, m.ID, p[3]); e != nil {
			return 500, nil
		}
		if _, e := c.tx.Exec("INSERT INTO client_events(account,kind,object,version) VALUES(?,'message.upsert',?,?)", c.Account, m.ID, c.version+1); e != nil {
			return 500, nil
		}
		return 204, nil
	}
	if len(c.data) == 0 {
		return 400, nil
	}
	for k, v := range c.data {
		b, ok := v.(bool)
		if !ok {
			return 400, nil
		}
		switch k {
		case "read":
			m.IsRead = b
		case "starred":
			m.IsStarred = b
		default:
			return 400, nil
		}
	}
	if db.UpdateMessageFlags(c.r.Context(), c.tx, m.ID, m.IsRead, m.IsStarred) != nil {
		return 500, nil
	}
	j = c.summary(m)
	if j == nil {
		return 500, nil
	}
	return 200, j
}
