package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nil-err/letterroost/internal/crypto"
)

func snapshotState(t *testing.T, dir string) map[string]string {
	t.Helper()
	state := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		var data []byte
		if info.Mode().IsRegular() {
			data, err = os.ReadFile(path)
			if err != nil {
				return err
			}
		}
		state[path] = fmt.Sprintf("%v %d %x", info.Mode(), info.ModTime().UnixNano(), sha256.Sum256(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func requireSnapshotOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestCheckMasterKey(t *testing.T) {
	t.Setenv("MAILHUB_ADMIN_USER", "fixture")
	key, err := crypto.GenerateKeyBase64()
	requireSnapshotOK(t, err)
	other, err := crypto.GenerateKeyBase64()
	requireSnapshotOK(t, err)
	c, err := crypto.NewFromString(key)
	requireSnapshotOK(t, err)
	password, err := c.EncryptCredentials(&crypto.AccountCredentials{Password: "synthetic-password"})
	requireSnapshotOK(t, err)
	token, err := c.EncryptCredentials(&crypto.AccountCredentials{RefreshToken: "synthetic-refresh"})
	requireSnapshotOK(t, err)
	hook, err := c.EncryptString("synthetic-secret")
	requireSnapshotOK(t, err)
	wrong, err := crypto.NewFromString(other)
	requireSnapshotOK(t, err)
	mixed, err := wrong.EncryptString("synthetic-secret")
	requireSnapshotOK(t, err)

	for _, tc := range []struct {
		name, key, first, second, secret string
		code                             int
		message                          string
	}{
		{"all", key, password, token, hook, 0, "verified 3"},
		{"web", key, "", "", "", 0, "verified 1"},
		{"wrong-web", other, "", "", "", 1, "cannot read"},
		{"only-hook", key, "", "", hook, 0, "verified 1"},
		{"wrong", other, password, token, hook, 1, "cannot read"},
		{"mixed", key, password, token, mixed, 1, "cannot read"},
		{"truncated", key, password, token[:20], hook, 1, "cannot read"},
		{"invalid-json", key, hook, token, "", 1, "cannot read"},
		{"whitespace", key, password, "", " ", 1, "cannot read"},
		{"none", key, "", "", "", 3, "unverified"},
		{"invalid", "synthetic-invalid", password, "", "", 1, "missing or invalid"},
		{"unset", "", password, "", "", 1, "missing or invalid"},
		{"missing", key, "", "", "", 1, "cannot read"},
		{"broken", key, "", "", "", 1, "cannot read"},
		{"missing-table", key, password, "", "", 1, "cannot read"},
		{"-wal", key, password, "", "", 1, "cannot read"},
		{"-shm", key, password, "", "", 1, "cannot read"},
		{"-journal", key, password, "", "", 1, "cannot read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "synthetic-private")
			path := filepath.Join(dir, "db", "mailhub.sqlite")
			if tc.name != "missing" {
				requireSnapshotOK(t, os.MkdirAll(filepath.Dir(path), 0700))
				if tc.name == "broken" {
					requireSnapshotOK(t, os.WriteFile(path, []byte("synthetic-broken"), 0600))
				} else {
					db, err := sql.Open("sqlite", path)
					requireSnapshotOK(t, err)
					exec := func(query string, args ...any) { _, err := db.Exec(query, args...); requireSnapshotOK(t, err) }
					exec("PRAGMA journal_mode=WAL")
					exec("CREATE TABLE accounts(name TEXT, encrypted_credentials TEXT)")
					exec("INSERT INTO accounts VALUES ('synthetic-user',?),('synthetic-user2',?)", tc.first, tc.second)
					if tc.name != "missing-table" {
						exec("CREATE TABLE webhook_subscriptions(encrypted_secret TEXT)")
						exec("INSERT INTO webhook_subscriptions VALUES (?)", tc.secret)
					}
					if strings.HasSuffix(tc.name, "web") {
						sealed, err := c.EncryptBound([]byte("fixture"), crypto.AuthenticatorPurpose("fixture"))
						requireSnapshotOK(t, err)
						exec("CREATE TABLE web_authenticator(id INTEGER, sealed TEXT)")
						exec("INSERT INTO web_authenticator VALUES(1,?)", sealed)
					}
					requireSnapshotOK(t, db.Close())
					if strings.HasPrefix(tc.name, "-") {
						requireSnapshotOK(t, os.WriteFile(path+tc.name, []byte("synthetic"), 0600))
					}
				}
			}
			t.Setenv(crypto.DefaultMasterKeyEnv, tc.key)
			before := snapshotState(t, filepath.Dir(dir))
			var out, diag bytes.Buffer
			code := run([]string{"check-master-key", "--data-dir", dir}, &out, &diag)
			if !reflect.DeepEqual(before, snapshotState(t, filepath.Dir(dir))) {
				t.Fatal("changed snapshot or directory")
			}
			combined := out.String() + diag.String()
			for _, s := range []string{key, other, password, token, hook, mixed, "synthetic", "v1:", dir} {
				if strings.Contains(combined, s) {
					t.Fatal("sensitive output")
				}
			}
			if code != tc.code || !strings.Contains(combined, tc.message) || (code != 0 && out.Len() != 0) || (code == 0 && diag.Len() != 0) {
				t.Fatalf("unexpected result, exit %d", code)
			}
		})
	}
	var output bytes.Buffer
	if run([]string{"check-master-key", "--" + key}, &output, &output) != 2 || strings.Contains(output.String(), key) {
		t.Fatal("unsafe argument handling")
	}
}
