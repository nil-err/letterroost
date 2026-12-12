package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
)

// authenticatorState mirrors the encrypted row the Web server keeps in
// web_authenticator. Only the epoch is changed; the authenticator secret,
// the used-code counter and the password fingerprint are preserved.
type authenticatorState struct {
	Epoch               string `json:"Epoch"`
	Secret              string `json:"Secret"`
	LastStep            int64  `json:"LastStep"`
	PasswordFingerprint string `json:"PasswordFingerprint,omitempty"`
}

// runRevokeSessions invalidates every Web and iOS session of an offline data
// directory. Run it after restoring an old database snapshot and before
// starting the server on the restored copy.
func runRevokeSessions(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("revoke-sessions", flag.ContinueOnError)
	// Flag diagnostics can echo arbitrary arguments. Keep all output bounded.
	fs.SetOutput(io.Discard)
	dir := fs.String("data-dir", "", "offline restored data directory")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *dir == "" {
		fmt.Fprintln(stderr, "Usage: mailhub revoke-sessions --data-dir DIR (offline snapshot only)")
		return 2
	}
	c, err := crypto.NewFromEnv("")
	if err != nil {
		fmt.Fprintln(stderr, "revoke-sessions: missing or invalid MAILHUB_MASTER_KEY")
		return 1
	}
	user := strings.TrimSpace(os.Getenv("MAILHUB_ADMIN_USER"))
	if user == "" {
		user = "admin"
	}
	if err := revokeOfflineSessions(context.Background(), *dir, c, user); err != nil {
		fmt.Fprintln(stderr, "revoke-sessions: cannot revoke sessions in offline snapshot")
		return 1
	}
	fmt.Fprintln(stdout, "revoke-sessions: all previous Web and iOS sessions revoked")
	return 0
}

func revokeOfflineSessions(ctx context.Context, dir string, c *crypto.Cipher, adminUser string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	path, err := resolveExistingSQLiteDB(abs)
	if err != nil {
		return err
	}
	// A running server, or a snapshot with pending transactions, must not be
	// edited underneath. Require the same quiescent standalone file as
	// check-master-key.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return errors.New("standalone snapshot required")
		}
	}
	// Check the key before anything could change the file. Opening it the way
	// the server does would switch it to WAL and apply new migrations even
	// when the key turns out to be wrong.
	sealed, err := readOfflineAuthenticator(ctx, path, adminUser, c)
	if err != nil {
		return err
	}
	updated, err := rotateOfflineEpoch(sealed, c, adminUser)
	if err != nil {
		return err
	}
	// Keep the snapshot's own journal mode and schema. Only the authenticator
	// row is written, in one transaction, and no migration runs.
	u := &url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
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
	result, err := sqlDB.ExecContext(ctx, "UPDATE web_authenticator SET sealed=? WHERE id=1 AND sealed=?", updated, sealed)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("authenticator state changed concurrently")
	}
	return nil
}

// readOfflineAuthenticator reads the administrator's encrypted authenticator
// state without opening the database for writing. It fails when the snapshot
// has no initialized state, or when the master key does not decrypt it.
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
		return "", db.ErrAuthenticatorUninitialized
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

// rotateOfflineEpoch seals a new epoch into the authenticator state. The
// secret, the used-code counter and the password fingerprint are carried over.
func rotateOfflineEpoch(sealed string, c *crypto.Cipher, adminUser string) (string, error) {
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
