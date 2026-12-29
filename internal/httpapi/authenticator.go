package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
)

var errFactor = errors.New("Web authenticator state unavailable or incompatible")

const sessionValidationCacheTTL = 5 * time.Second

type authenticator struct {
	db      *sql.DB
	cipher  *crypto.Cipher
	purpose []byte
	now     func() time.Time

	// Serialize password checks and attempts for the single administrator.
	mu       sync.Mutex
	attempts *auth.LoginLimiter
	pending  *enrollment

	// In-process cache for Web Session Epoch and short-TTL revoked JTI set (LR-10).
	// Monotonic generation counters prevent stale DB snapshots read before a logout or
	// epoch rotation from overwriting newer invalidation state.
	cacheMu         sync.RWMutex
	epochGen        uint64
	cachedEpoch     string
	cachedEpochAt   time.Time
	revokedGen      uint64
	revokedJTIs     map[string]int64
	revokedLoadedAt time.Time
}

type factorState struct {
	ConfirmedAt *time.Time `json:",omitempty"`
	Epoch       string
	Secret      string
	LastStep    int64
	// PasswordFingerprint is an HMAC of the configured password hash under a
	// key derived from the master key. It reveals nothing about the password
	// and changes whenever MAILHUB_ADMIN_PASSWORD_HASH changes.
	PasswordFingerprint string `json:",omitempty"`
	sealed              string
}

// passwordFingerprint binds the session epoch to the configured password.
// A keyed digest is used so the stored value cannot be compared against
// guessed password hashes without the master key.
func (a *authenticator) passwordFingerprint(passwordHash string) string {
	mac := hmac.New(sha256.New, a.cipher.DeriveKey("letterroost.web-password-fingerprint.v1"))
	mac.Write([]byte(passwordHash))
	return hex.EncodeToString(mac.Sum(nil))
}

type enrollment struct {
	api                        bool
	session, epoch, id, secret string
	expires                    time.Time
}

func randomBase32() string {
	var b [20]byte
	rand.Read(b[:])
	return base32.StdEncoding.EncodeToString(b[:])
}

func (s *Server) initAuthenticator() error {
	a := &authenticator{db: s.store.DB(), cipher: s.cipher, now: s.now, attempts: auth.NewLoginLimiter(5, 5*time.Minute, s.now)}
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
	// Work out every change this start needs before writing any of them.
	// Each write replaces the stored ciphertext, so a second write that
	// still compared against the old one would match no row.
	var f factorState
	passwordChanged := false
	if raw == "fresh" {
		// A new installation. Only the migration creates a fresh row.
		f = factorState{sealed: raw, Secret: s.cfg.AdminTOTPSecret, Epoch: randomBase32()}
	} else {
		var err error
		if f, err = a.read(); err != nil {
			return err
		}
		// Allow operators to add the initial factor to a password-only Web.
		// Once enabled, only a verified enrollment can replace it.
		if f.Secret == "" && s.cfg.AdminTOTPSecret != "" {
			f.Secret = s.cfg.AdminTOTPSecret
			f.Epoch = randomBase32()
		}
	}
	// A changed administrator password revokes every session issued before
	// the change. Upgrading an existing installation only records the
	// fingerprint, so the upgrade itself does not log anybody out.
	fingerprint := a.passwordFingerprint(s.cfg.AdminPasswordHash)
	if f.PasswordFingerprint == "" {
		// First start after the upgrade, or a brand new installation.
		f.PasswordFingerprint = fingerprint
	} else if f.PasswordFingerprint != fingerprint {
		f.PasswordFingerprint, f.Epoch = fingerprint, randomBase32()
		passwordChanged = true
	}
	if err := s.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		if err := a.saveTo(tx, f); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE sessions SET revoked_at=? WHERE revoked_at IS NULL AND epoch!=?", db.FormatTime(s.now()), f.Epoch)
		if err != nil {
			return err
		}
		if passwordChanged {
			_, err = tx.Exec("INSERT INTO auth_audit_logs(id,occurred_at,actor_kind,event,outcome) VALUES(?,?,'system','password_change','ok')", randomBase32(), db.FormatTime(s.now()))
		}
		return err
	}); err != nil {
		return err
	}
	a.publishEpoch(f.Epoch)
	if passwordChanged {
		s.logger.Warn("administrator password changed; all previous sessions revoked")
	}
	s.cfg.AdminTOTPSecret = ""
	if err := db.PruneRevokedSessions(context.Background(), a.db, s.now()); err != nil {
		return errFactor
	}
	if err := a.refreshRevokedCache(); err != nil {
		return errFactor
	}
	s.sessions = s.sessions.WithValidation(func(c *auth.SessionClaims) bool {
		if c.Username != s.cfg.AdminUser || c.Nonce == "" {
			return false
		}
		state, err := a.read()
		epoch := state.Epoch
		if err != nil || c.Epoch != epoch {
			return false
		}
		revoked, err := db.IsSessionRevoked(context.Background(), a.db, c.Nonce)
		return err == nil && !revoked
	})
	return nil
}

func (a *authenticator) currentEpochCached() (string, error) {
	now := a.now()
	a.cacheMu.RLock()
	startGen := a.epochGen
	if a.cachedEpoch != "" && !a.cachedEpochAt.IsZero() && now.Sub(a.cachedEpochAt) < sessionValidationCacheTTL && !now.Before(a.cachedEpochAt) {
		ep := a.cachedEpoch
		a.cacheMu.RUnlock()
		return ep, nil
	}
	a.cacheMu.RUnlock()

	f, err := a.read()
	if err != nil {
		return "", err
	}
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if a.epochGen != startGen {
		// An epoch rotation happened while our DB read was in flight; discard stale snapshot.
		if a.cachedEpoch != "" {
			return a.cachedEpoch, nil
		}
		return f.Epoch, nil
	}
	a.cachedEpoch = f.Epoch
	a.cachedEpochAt = now
	return f.Epoch, nil
}

func (a *authenticator) refreshRevokedCache() error {
	now := a.now()
	a.cacheMu.RLock()
	startGen := a.revokedGen
	a.cacheMu.RUnlock()

	list, err := db.ListActiveRevokedSessions(context.Background(), a.db, now)
	if err != nil {
		return err
	}
	a.cacheMu.Lock()
	if a.revokedGen == startGen {
		a.revokedJTIs = list
		a.revokedLoadedAt = now
	}
	a.cacheMu.Unlock()
	return nil
}

func (a *authenticator) recordRevoked(jti string, expiresAt time.Time) {
	if a == nil || jti == "" {
		return
	}
	a.cacheMu.Lock()
	a.revokedGen++
	// Copy-on-write replacement ensures any published revokedJTIs map is immutable.
	next := make(map[string]int64, len(a.revokedJTIs)+1)
	for k, v := range a.revokedJTIs {
		next[k] = v
	}
	next[jti] = expiresAt.UTC().Unix()
	a.revokedJTIs = next
	a.cacheMu.Unlock()
}

func (a *authenticator) isRevokedCached(jti string) (bool, error) {
	now := a.now()
	nowUnix := now.UTC().Unix()
	a.cacheMu.RLock()
	if a.revokedJTIs != nil && !a.revokedLoadedAt.IsZero() && now.Sub(a.revokedLoadedAt) < sessionValidationCacheTTL && !now.Before(a.revokedLoadedAt) {
		exp, exists := a.revokedJTIs[jti]
		a.cacheMu.RUnlock()
		return exists && exp >= nowUnix, nil
	}
	startGen := a.revokedGen
	a.cacheMu.RUnlock()

	list, err := db.ListActiveRevokedSessions(context.Background(), a.db, now)
	if err != nil {
		return false, err
	}
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if a.revokedGen == startGen {
		a.revokedJTIs = list
		a.revokedLoadedAt = now
		exp, exists := a.revokedJTIs[jti]
		return exists && exp >= nowUnix, nil
	}
	// A concurrent logout/revocation arrived during our DB read: discard the stale cache
	// timestamp update, but evaluate both the newer in-memory map and the DB snapshot under
	// the same lock so neither map is ever accessed without synchronization.
	if expCached, inCached := a.revokedJTIs[jti]; inCached && expCached >= nowUnix {
		return true, nil
	}
	expSnap, inSnap := list[jti]
	return inSnap && expSnap >= nowUnix, nil
}

func (a *authenticator) read() (factorState, error) {
	return a.readFrom(a.db)
}

func (a *authenticator) readFrom(q db.DBTX) (factorState, error) {
	var f factorState
	if err := q.QueryRowContext(context.Background(), "SELECT sealed FROM web_authenticator WHERE id=1").Scan(&f.sealed); err != nil {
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
	if err := a.saveTo(a.db, f); err != nil {
		return err
	}
	a.publishEpoch(f.Epoch)
	return nil
}

func (a *authenticator) saveTo(q db.DBTX, f factorState) error {
	data, err := json.Marshal(f)
	if err != nil {
		return errFactor
	}
	sealed, err := a.cipher.EncryptBound(data, a.purpose)
	if err != nil {
		return errFactor
	}
	result, err := q.ExecContext(context.Background(), "UPDATE web_authenticator SET sealed=? WHERE id=1 AND sealed=?", sealed, f.sealed)
	if err != nil {
		return errFactor
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errFactor
	}
	return nil
}

func (a *authenticator) publishEpoch(epoch string) {
	a.cacheMu.Lock()
	a.epochGen++
	a.cachedEpoch = epoch
	a.cachedEpochAt = a.now()
	a.cacheMu.Unlock()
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
