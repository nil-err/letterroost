package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"

	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
)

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
		fmt.Fprintln(stderr, "revoke-sessions: missing or invalid LETTERROOST_MASTER_KEY / MAILHUB_MASTER_KEY")
		return 1
	}
	user := envWithFallback("ADMIN_USER")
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
	return db.RevokeOfflineSessions(ctx, path, c, adminUser)
}
