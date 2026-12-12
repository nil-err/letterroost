package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/crypto"
)

// ErrAuthenticatorUninitialized is returned when the stored authenticator
// state has not been initialized by a running server yet.
var ErrAuthenticatorUninitialized = errors.New("web authenticator state is not initialized")

// RevokeSession records a logged-out session nonce. The entry only needs to
// live as long as the token itself, so callers pass the token's expiry.
func RevokeSession(ctx context.Context, q DBTX, jti string, expiresAt time.Time) error {
	_, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO web_session_revoked(jti, expires_at) VALUES(?, ?)`,
		jti, expiresAt.UTC().Unix())
	return err
}

// IsSessionRevoked reports whether a session nonce was logged out.
func IsSessionRevoked(ctx context.Context, q DBTX, jti string) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM web_session_revoked WHERE jti=?`, jti).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// PruneRevokedSessions drops entries whose token has already expired.
func PruneRevokedSessions(ctx context.Context, q DBTX, now time.Time) error {
	_, err := q.ExecContext(ctx, `DELETE FROM web_session_revoked WHERE expires_at < ?`, now.UTC().Unix())
	return err
}

// authenticatorState mirrors the encrypted row the Web server keeps in
// web_authenticator. Only the epoch is changed; the authenticator secret,
// the used-code counter and the password fingerprint are preserved.
type authenticatorState struct {
	Epoch               string `json:"Epoch"`
	Secret              string `json:"Secret"`
	LastStep            int64  `json:"LastStep"`
	PasswordFingerprint string `json:"PasswordFingerprint,omitempty"`
}

// RevokeSessions invalidates every Web and iOS session of an offline database
// by rotating the session epoch inside the encrypted authenticator state.
// Run it after restoring an old database snapshot, before starting the server.
// It needs the master key and administrator user the instance uses.
func RevokeSessions(ctx context.Context, store *Store, cipher *crypto.Cipher, adminUser string) error {
	if store == nil || cipher == nil {
		return errors.New("store and cipher are required")
	}
	var sealed string
	err := store.db.QueryRowContext(ctx, "SELECT sealed FROM web_authenticator WHERE id=1").Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && sealed == "fresh") {
		return ErrAuthenticatorUninitialized
	}
	if err != nil {
		return err
	}
	purpose := crypto.AuthenticatorPurpose(adminUser)
	data, err := cipher.DecryptBound(sealed, purpose)
	if err != nil {
		return fmt.Errorf("decrypt authenticator state: %w", err)
	}
	var state authenticatorState
	if err := json.Unmarshal(data, &state); err != nil || strings.TrimSpace(state.Epoch) == "" {
		return errors.New("authenticator state is malformed")
	}
	var b [20]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	state.Epoch = base32.StdEncoding.EncodeToString(b[:])
	plain, err := json.Marshal(state)
	if err != nil {
		return err
	}
	updated, err := cipher.EncryptBound(plain, purpose)
	if err != nil {
		return err
	}
	result, err := store.db.ExecContext(ctx, "UPDATE web_authenticator SET sealed=? WHERE id=1 AND sealed=?", updated, sealed)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("authenticator state changed concurrently")
	}
	// The new epoch already invalidates every earlier token. Keep the
	// per-token list so tokens that were logged out before the snapshot stay
	// logged out even if a later restore brings back an older epoch.
	return nil
}
