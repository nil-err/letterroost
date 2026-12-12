package main

import (
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/nil-err/letterroost/internal/crypto"
)

func runCheckMasterKey(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("check-master-key", flag.ContinueOnError)
	// Flag diagnostics can echo arbitrary arguments. Keep all output bounded.
	fs.SetOutput(io.Discard)
	dir := fs.String("data-dir", "", "offline restored data directory")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *dir == "" {
		fmt.Fprintln(stderr, "Usage: mailhub check-master-key --data-dir DIR (offline snapshot only)")
		return 2
	}
	c, err := crypto.NewFromEnv("")
	if err != nil {
		fmt.Fprintln(stderr, "check-master-key: missing or invalid MAILHUB_MASTER_KEY")
		return 1
	}
	count, err := checkSnapshotKey(*dir, c)
	if err != nil {
		fmt.Fprintln(stderr, "check-master-key: cannot read offline snapshot or decrypt all ciphertexts")
		return 1
	}
	if count == 0 {
		fmt.Fprintln(stderr, "check-master-key: no ciphertext; master key unverified")
		return 3
	}
	fmt.Fprintf(stdout, "check-master-key: verified %d ciphertext(s)\n", count)
	return 0
}

func checkSnapshotKey(dir string, c *crypto.Cipher) (int, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return 0, err
	}
	path, err := resolveExistingSQLiteDB(abs)
	if err != nil {
		return 0, err
	}
	// immutable avoids even creating WAL/SHM files. It requires a standalone,
	// quiescent snapshot; never silently ignore potentially pending transactions.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return 0, errors.New("standalone snapshot required")
		}
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&immutable=1&_pragma=query_only(ON)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return 0, err
	}
	defer db.Close()
	rows, err := db.Query(`
 SELECT 1, encrypted_credentials FROM accounts
 UNION ALL
 SELECT 0, encrypted_secret FROM webhook_subscriptions`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var account bool
		var encrypted string
		if err := rows.Scan(&account, &encrypted); err != nil {
			return 0, err
		}
		if encrypted == "" {
			continue
		}
		if account {
			_, err = c.DecryptCredentials(encrypted)
		} else {
			_, err = c.DecryptString(encrypted)
		}
		if err != nil {
			return 0, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// Older offline snapshots predate the authenticator migration.
	var hasFactor bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='web_authenticator')").Scan(&hasFactor); err != nil {
		return 0, err
	}
	if hasFactor {
		var sealed string
		if err := db.QueryRow("SELECT sealed FROM web_authenticator WHERE id=1").Scan(&sealed); err != nil {
			return 0, err
		}
		if sealed != "fresh" {
			user := strings.TrimSpace(os.Getenv("MAILHUB_ADMIN_USER"))
			if user == "" {
				user = "admin"
			}
			if _, err := c.DecryptBound(sealed, crypto.AuthenticatorPurpose(user)); err != nil {
				return 0, err
			}
			count++
		}
	}
	return count, nil
}
