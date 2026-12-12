package httpapi

import (
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
)

var errFactor = errors.New("Web authenticator state unavailable or incompatible")

type authenticator struct {
	db      *sql.DB
	cipher  *crypto.Cipher
	purpose []byte

	// Serialize password checks and attempts for the single administrator.
	mu       sync.Mutex
	attempts *auth.LoginLimiter
	pending  *enrollment
}

type factorState struct {
	Epoch    string
	Secret   string
	LastStep int64
	sealed   string
}

type enrollment struct {
	session, epoch, id, secret string
	expires                    time.Time
}

func randomBase32() string {
	var b [20]byte
	rand.Read(b[:])
	return base32.StdEncoding.EncodeToString(b[:])
}

func (s *Server) initAuthenticator() error {
	a := &authenticator{db: s.store.DB(), cipher: s.cipher, attempts: auth.NewLoginLimiter(5, 5*time.Minute, s.now)}
	if s.cfg.AdminTOTPSecret != "" {
		if _, err := auth.DecodeTOTPSecret(s.cfg.AdminTOTPSecret); err != nil {
			return errFactor
		}
	}
	if a.cipher == nil {
		return errFactor
	}
	a.purpose = crypto.AuthenticatorPurpose(s.cfg.AdminUser)
	s.factor = a
	// Only the migration creates a fresh row. A missing or corrupt row must
	// never be interpreted as a password-only installation.
	var raw string
	if err := a.db.QueryRow("SELECT sealed FROM web_authenticator WHERE id=1").Scan(&raw); err != nil {
		return errFactor
	}
	if raw == "fresh" {
		f := factorState{sealed: raw, Secret: s.cfg.AdminTOTPSecret, Epoch: randomBase32()}
		if err := a.save(f); err != nil {
			return err
		}
	}
	f, err := a.read()
	if err != nil {
		return err
	}
	// Allow operators to add the initial factor to a password-only Web.
	// Once enabled, only a verified enrollment can replace it.
	if f.Secret == "" && s.cfg.AdminTOTPSecret != "" {
		f.Secret = s.cfg.AdminTOTPSecret
		f.Epoch = randomBase32()
		if err := a.save(f); err != nil {
			return err
		}
	}
	s.cfg.AdminTOTPSecret = ""
	s.sessions = s.sessions.WithValidation(func(c *auth.SessionClaims) bool {
		f, err := a.read()
		return err == nil && c.Username == s.cfg.AdminUser && c.Epoch == f.Epoch
	})
	return nil
}

func (a *authenticator) read() (factorState, error) {
	var f factorState
	if err := a.db.QueryRow("SELECT sealed FROM web_authenticator WHERE id=1").Scan(&f.sealed); err != nil {
		return f, errFactor
	}
	data, err := a.cipher.DecryptBound(f.sealed, a.purpose)
	if err != nil || json.Unmarshal(data, &f) != nil || f.Epoch == "" {
		return f, errFactor
	}
	if f.Secret != "" {
		if _, err := auth.DecodeTOTPSecret(f.Secret); err != nil {
			return f, errFactor
		}
	}
	return f, nil
}

// Compare the exact authenticated snapshot to prevent concurrent stale writes,
// including duplicate counter consumption across server processes.
func (a *authenticator) save(f factorState) error {
	data, err := json.Marshal(f)
	if err != nil {
		return errFactor
	}
	sealed, err := a.cipher.EncryptBound(data, a.purpose)
	if err != nil {
		return errFactor
	}
	result, err := a.db.Exec("UPDATE web_authenticator SET sealed=? WHERE id=1 AND sealed=?", sealed, f.sealed)
	if err != nil {
		return errFactor
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errFactor
	}
	return nil
}

func (s *Server) currentFactor() (factorState, error) {
	if s.factor == nil { // legacy standalone listeners have no settings routes
		return factorState{Secret: s.cfg.AdminTOTPSecret}, nil
	}
	return s.factor.read()
}

func (s *Server) totpRequired() bool {
	f, err := s.currentFactor()
	return err != nil || f.Secret != ""
}

func (s *Server) consume(f factorState, code string) (bool, error) {
	step, ok := auth.MatchTOTP(f.Secret, code, s.now())
	if !ok || step <= f.LastStep {
		return false, nil
	}
	if s.factor == nil {
		return true, nil
	}
	f.LastStep = step
	return true, s.factor.save(f)
}
