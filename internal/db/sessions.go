package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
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

// ListActiveRevokedSessions loads all non-expired revoked session JTIs mapped to their expiry unix timestamp.
func ListActiveRevokedSessions(ctx context.Context, q DBTX, now time.Time) (map[string]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT jti, expires_at FROM web_session_revoked WHERE expires_at >= ?`, now.UTC().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]int64)
	for rows.Next() {
		var jti string
		var exp int64
		if err := rows.Scan(&jti, &exp); err != nil {
			return nil, err
		}
		out[jti] = exp
	}
	return out, rows.Err()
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
	ConfirmedAt         *time.Time `json:",omitempty"`
	Epoch               string     `json:"Epoch"`
	Secret              string     `json:"Secret"`
	LastStep            int64      `json:"LastStep"`
	PasswordFingerprint string     `json:"PasswordFingerprint,omitempty"`
}

// RevokeOfflineSessions invalidates every Web and iOS session in a quiescent offline
// SQLite snapshot file without switching journal mode or running migrations.
// It checks sidecars and decrypts the authenticator read-only before opening for write.
func RevokeOfflineSessions(ctx context.Context, sqlitePath string, cipher *crypto.Cipher, adminUser string) error {
	if strings.TrimSpace(sqlitePath) == "" || cipher == nil {
		return errors.New("sqlite path and cipher are required")
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(sqlitePath + suffix); !errors.Is(err, os.ErrNotExist) {
			return errors.New("standalone snapshot required")
		}
	}
	sealed, err := readOfflineAuthenticator(ctx, sqlitePath, adminUser, cipher)
	if err != nil {
		return err
	}
	updated, err := rotateSealedEpoch(sealed, cipher, adminUser)
	if err != nil {
		return err
	}
	// Rotate the epoch and revoke v12 rows together, without migrating older snapshots.
	u := &url.URL{Scheme: "file", Path: filepath.ToSlash(sqlitePath)}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(DELETE)")
	u.RawQuery = q.Encode()
	sqlDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE web_authenticator SET sealed=? WHERE id=1 AND sealed=?", updated, sealed)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("authenticator state changed concurrently")
	}
	// The new epoch already invalidates every earlier token. Keep the
	// per-token list so tokens that were logged out before the snapshot stay
	// logged out even if a later restore brings back an older epoch.
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='sessions')").Scan(&exists); err != nil {
		return err
	}
	if exists {
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET revoked_at=? WHERE revoked_at IS NULL", FormatTime(time.Now())); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func readOfflineAuthenticator(ctx context.Context, path, adminUser string, c *crypto.Cipher) (string, error) {
	u := &url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&immutable=1&_pragma=query_only(ON)"}
	sqlDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		return "", err
	}
	defer sqlDB.Close()
	var sealed string
	err = sqlDB.QueryRowContext(ctx, "SELECT sealed FROM web_authenticator WHERE id=1").Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && sealed == "fresh") {
		return "", ErrAuthenticatorUninitialized
	}
	if err != nil {
		return "", err
	}
	purpose := crypto.AuthenticatorPurpose(adminUser)
	data, err := c.DecryptBound(sealed, purpose)
	if err != nil {
		return "", fmt.Errorf("decrypt authenticator state: %w", err)
	}
	var state struct {
		Epoch string `json:"Epoch"`
	}
	if err := json.Unmarshal(data, &state); err != nil || strings.TrimSpace(state.Epoch) == "" {
		return "", errors.New("authenticator state is malformed")
	}
	return sealed, nil
}

func rotateSealedEpoch(sealed string, c *crypto.Cipher, adminUser string) (string, error) {
	purpose := crypto.AuthenticatorPurpose(adminUser)
	data, err := c.DecryptBound(sealed, purpose)
	if err != nil {
		return "", fmt.Errorf("decrypt authenticator state: %w", err)
	}
	var state authenticatorState
	if err := json.Unmarshal(data, &state); err != nil || strings.TrimSpace(state.Epoch) == "" {
		return "", errors.New("authenticator state malformed")
	}
	var b [20]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	state.Epoch = base32.StdEncoding.EncodeToString(b[:])
	plain, err := json.Marshal(state)
	if err != nil {
		return "", err
	}
	return c.EncryptBound(plain, purpose)
}
