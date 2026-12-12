package clientapi

import (
	"database/sql"
	"slices"
	"strings"
	"time"
)

func (s *Server) expire(now int64) error {
	if _, err := s.db.Exec("DELETE FROM client_grants WHERE hard_until<=? OR idle_until<=?", now, now); err != nil {
		return err
	}
	_, err := s.db.Exec("DELETE FROM client_cursors WHERE expires<=?", now)
	return err
}

func (s *Server) deviceList() ([]J, error) {
	rows, err := s.db.Query("SELECT id,account,scopes,last_access FROM client_grants WHERE registration=?", s.registration)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []J{}
	for rows.Next() {
		var id, account, scope string
		var last int64
		if err := rows.Scan(&id, &account, &scope, &last); err != nil {
			return nil, err
		}
		items = append(items, J{"device_id": id, "account_id": account, "scopes": strings.Fields(scope), "last_access": time.Unix(0, last).UTC(), "client": s.cfg.ClientName})
	}
	return items, rows.Err()
}

// The first write serializes replay detection with rotation. A replay must
// commit the family deletion even though the OAuth response is invalid_grant.
func (s *Server) rotate(old, access, refresh string, now time.Time) (grant, error) {
	var g grant
	tx, err := s.db.Begin()
	if err != nil {
		return g, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM client_grants WHERE registration=? AND id IN
 (SELECT device FROM client_used_refresh WHERE hash=?)`, s.registration, old)
	if err != nil {
		return g, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return g, err
	}
	if n > 0 {
		if err = tx.Commit(); err != nil {
			return g, err
		}
		return g, sql.ErrNoRows
	}
	var scope string
	err = tx.QueryRow(`UPDATE client_grants SET access_hash=?,refresh_hash=?,access_until=?,idle_until=?,last_access=?
 WHERE registration=? AND refresh_hash=? AND idle_until>? AND hard_until>?
 AND account IN (SELECT id FROM accounts WHERE sensitivity='personal' AND sync_status!='disabled')
 RETURNING id,account,scopes`, access, refresh, now.Add(900*time.Second).UnixNano(), now.Add(30*24*time.Hour).UnixNano(), now.UnixNano(), s.registration, old, now.UnixNano(), now.UnixNano()).Scan(&g.ID, &g.Account, &scope)
	if err != nil {
		return g, err
	}
	if !slices.Contains(s.cfg.Accounts, g.Account) {
		return g, sql.ErrNoRows
	}
	g.Scopes = strings.Fields(scope)
	if _, err = tx.Exec("INSERT INTO client_used_refresh(hash,device) VALUES(?,?)", old, g.ID); err != nil {
		return g, err
	}
	return g, tx.Commit()
}
