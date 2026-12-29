package httpapi

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mcp"
)

// The epoch and all session changes commit together. Never publish an epoch before commit.
func (s *Server) changeFactor(r *http.Request, c *session, keep string, apply func(*factorState, *sql.Tx) error) error {
	var epoch string
	err := s.store.WithTx(r.Context(), func(tx *sql.Tx) error {
		if err := s.live(tx, c); err != nil {
			return err
		}
		f, err := s.factor.readFrom(tx)
		if err != nil {
			return err
		}
		if err = apply(&f, tx); err != nil {
			return err
		}
		epoch = randomBase32()
		f.Epoch = epoch
		if err = s.factor.saveTo(tx, f); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE sessions SET revoked_at=? WHERE revoked_at IS NULL AND id!=?", db.FormatTime(s.now()), keep); err != nil {
			return err
		}
		if keep != "" {
			_, err = tx.Exec("UPDATE sessions SET epoch=? WHERE id=? AND username=?", epoch, keep, c.Username)
		}
		return err
	})
	if err == nil {
		s.factor.publishEpoch(epoch)
	}
	return err
}

func (s *Server) replaceRecovery(tx *sql.Tx, enabled bool) ([]string, error) {
	if _, err := tx.Exec("DELETE FROM totp_recovery_codes WHERE username=?", s.cfg.AdminUser); err != nil {
		return nil, err
	}
	codes := []string{}
	if enabled {
		for range 8 {
			raw := randomBase32()[:12]
			_, err := tx.Exec("INSERT INTO totp_recovery_codes(id,username,code_hash,created_at) VALUES(?,?,?,?)", randomBase32(), s.cfg.AdminUser, mcp.HashToken(raw), db.FormatTime(s.now()))
			if err != nil {
				return nil, err
			}
			codes = append(codes, raw[:4]+"-"+raw[4:8]+"-"+raw[8:])
		}
	}
	return codes, nil
}

func (s *Server) handleTOTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" || r.Method == "HEAD" {
		s.handleMe(w, r)
		return
	}
	var req struct {
		ID       string `json:"enrollment_id"`
		OTP      string `json:"totp_code"`
		Old      string `json:"old_code"`
		Recovery string `json:"recovery_code"`
	}
	if !strictJSON(w, r, &req) {
		return
	}
	a := s.factor
	a.mu.Lock()
	defer a.mu.Unlock()
	c := current(r)
	now := s.now().UTC()
	action := r.URL.Path[len("/api/auth/totp/"):]
	event := "totp_" + action
	if action == "confirm" {
		event = "totp_enable"
	}
	if !s.allowed(w, r, event) {
		return
	}
	body := map[string]any{}
	var err error
	switch action {
	case "start":
		secret := randomBase32()
		p := &enrollment{api: true, session: c.Nonce, epoch: c.Epoch, id: randomBase32(), expires: now.Add(5 * time.Minute)}
		p.secret, err = a.cipher.EncryptBound([]byte(secret), []byte(p.id))
		if err != nil {
			unavailable(w)
			return
		}
		err = s.store.WithTx(r.Context(), func(tx *sql.Tx) error {
			if e := s.live(tx, c); e != nil {
				return e
			}
			f, e := a.readFrom(tx)
			if e != nil || f.Secret == "" {
				return e
			}
			if e = s.verifyCode(tx, &f, req.Old, ""); e != nil {
				return e
			}
			return a.saveTo(tx, f)
		})
		if err == nil {
			a.pending = p
			uri := "otpauth://totp/" + url.PathEscape("LetterRoost:"+c.Username) + "?secret=" + secret + "&issuer=LetterRoost&algorithm=SHA1&digits=6&period=30"
			body = map[string]any{"enrollment_id": p.id, "secret_base32": secret, "otpauth_uri": uri, "expires_at": p.expires}
		}
	case "confirm", "disable":
		enabled := action == "confirm"
		err = s.changeFactor(r, c, c.Nonce, func(f *factorState, tx *sql.Tx) error {
			if enabled {
				p := a.pending
				if p == nil || !p.api || p.session != c.Nonce || p.epoch != f.Epoch || req.ID != p.id || !now.Before(p.expires) {
					return errInvalidCode
				}
				secret, e := a.cipher.DecryptBound(p.secret, []byte(p.id))
				if e != nil {
					return errInvalidCode
				}
				step, ok := auth.MatchTOTP(string(secret), req.OTP, now)
				if !ok {
					return errInvalidCode
				}
				f.Secret = string(secret)
				f.LastStep = step
				f.ConfirmedAt = &now
			} else {
				if f.Secret == "" {
					return errInvalidCode
				}
				if e := s.verifyCode(tx, f, req.OTP, req.Recovery); e != nil {
					return e
				}
				f.Secret = ""
				f.LastStep = 0
				f.ConfirmedAt = nil
			}
			codes, e := s.replaceRecovery(tx, enabled)
			body["enabled"] = enabled
			if enabled {
				body["recovery_codes"] = codes
			}
			return e
		})
		if err == nil {
			a.pending = nil
			if !enabled && req.Recovery != "" {
				s.audit(r, c, "totp_recovery_used", "")
			}
		}
	case "recovery-codes":
		err = s.store.WithTx(r.Context(), func(tx *sql.Tx) error {
			if e := s.live(tx, c); e != nil {
				return e
			}
			f, e := a.readFrom(tx)
			if e != nil {
				return e
			}
			if f.Secret == "" || req.Recovery != "" {
				return errInvalidCode
			}
			if e = s.verifyCode(tx, &f, req.OTP, ""); e != nil {
				return e
			}
			if e = a.saveTo(tx, f); e != nil {
				return e
			}
			codes, e := s.replaceRecovery(tx, true)
			body["recovery_codes"] = codes
			body["enabled"] = true
			return e
		})
	default:
		err = fmt.Errorf("unknown TOTP operation")
	}
	if err == errInvalidCode || err == errMissingCode {
		s.deny(w, r, event, "totp_invalid", "invalid totp code")
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	s.audit(r, c, event, "")
	writeJSON(w, 200, body)
}
