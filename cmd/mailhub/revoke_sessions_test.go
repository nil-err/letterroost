package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/httpapi"
	"github.com/nil-err/letterroost/internal/storage"
)

// revokeFixture builds a data directory a server has issued a session for and
// then released, which is the state an offline restored snapshot is in.
// fixtureHash is fixed for the whole test. A freshly generated hash differs
// every call, which the server would correctly treat as a password change.
var fixtureHash = func() string {
	h, err := auth.HashPasswordWithParams("fixture-password", auth.Argon2Params{Memory: 8192, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	if err != nil {
		panic(err)
	}
	return h
}()

func revokeFixture(t *testing.T) (dir string, cipher *crypto.Cipher, sessions *auth.SessionManager, cookie string) {
	t.Helper()
	dir = t.TempDir()
	files, err := storage.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	store, err := db.Open(t.Context(), filepath.Join(dir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cipher, err = crypto.New([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	sessions, err = auth.NewSessionManager([]byte(strings.Repeat("s", 32)))
	if err != nil {
		t.Fatal(err)
	}
	s, err := httpapi.NewServer(store, files, cipher, archive.NewEngine(store, files), nil, nil, sessions, nil,
		httpapi.Config{AdminPasswordHash: fixtureHash})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": "fixture-password"})
	r := httptest.NewRequest("POST", "https://web.invalid/api/auth/login", strings.NewReader(string(body)))
	r.Header.Set("Origin", "https://web.invalid")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 || len(w.Result().Cookies()) != 1 {
		t.Fatalf("login got %d", w.Code)
	}
	c := w.Result().Cookies()[0]
	return dir, cipher, sessions, c.Name + "=" + c.Value
}

// sessionStatus starts a server on dir the way a real restart does and asks
// it whether the copied cookie is still accepted.
func sessionStatus(t *testing.T, dir string, cipher *crypto.Cipher, sessions *auth.SessionManager, cookie string) int {
	t.Helper()
	files, err := storage.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	store, err := db.Open(t.Context(), filepath.Join(dir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s, err := httpapi.NewServer(store, files, cipher, archive.NewEngine(store, files), nil, nil, sessions, nil,
		httpapi.Config{AdminPasswordHash: fixtureHash})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "https://web.invalid/api/auth/me", nil)
	r.Header.Set("Cookie", cookie)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w.Code
}

func TestRevokeSessionsCommand(t *testing.T) {
	dir, cipher, sessions, cookie := revokeFixture(t)
	// The command reads the master key from the environment, as an operator
	// would provide it. It is the same key the fixture encrypted with.
	t.Setenv("MAILHUB_MASTER_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	if got := sessionStatus(t, dir, cipher, sessions, cookie); got != 200 {
		t.Fatalf("before revoke got %d", got)
	}
	var out, errOut bytes.Buffer
	if code := runRevokeSessions([]string{"--data-dir", dir}, &out, &errOut); code != 0 {
		t.Fatalf("code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "revoked") {
		t.Fatal("missing confirmation")
	}
	if got := sessionStatus(t, dir, cipher, sessions, cookie); got != 401 {
		t.Fatalf("after revoke got %d", got)
	}
	// Re-running is harmless.
	if code := runRevokeSessions([]string{"--data-dir", dir}, &out, &errOut); code != 0 {
		t.Fatalf("second run code=%d stderr=%s", code, errOut.String())
	}
	// A wrong master key must be refused without changing the state.
	other, _ := crypto.New([]byte(strings.Repeat("x", 32)))
	if err := revokeOfflineSessions(t.Context(), dir, other, "admin"); err == nil {
		t.Fatal("wrong key accepted")
	}
	// A directory that still has a WAL file belongs to a running instance.
	wal := filepath.Join(dir, "db", "mailhub.sqlite-wal")
	if err := os.WriteFile(wal, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := revokeOfflineSessions(t.Context(), dir, cipher, "admin"); err == nil {
		t.Fatal("running instance accepted")
	}
}

func TestRevokeSessionsUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	for _, args := range [][]string{nil, {"--data-dir", ""}, {"--data-dir", "x", "extra"}} {
		if code := runRevokeSessions(args, &out, &errOut); code != 2 {
			t.Fatalf("%v code=%d", args, code)
		}
	}
	t.Setenv("MAILHUB_MASTER_KEY", "")
	if code := runRevokeSessions([]string{"--data-dir", t.TempDir()}, &out, &errOut); code != 1 {
		t.Fatalf("missing key code=%d", code)
	}
}

// offlineSnapshot builds the file an operator restores: a v7 or v8 database
// produced by an older release, holding a session the new release accepts.
// The file is a standalone snapshot, as backup-db writes one.
func offlineSnapshot(t *testing.T, version int) (dir string, cipher *crypto.Cipher, sessions *auth.SessionManager, cookie string) {
	t.Helper()
	dir, cipher, sessions, cookie = revokeFixture(t)
	path := filepath.Join(dir, "db", "mailhub.sqlite")
	// Bring the live database to a rest so it can be read and copied.
	files, err := storage.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	store, err := db.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.DB().ExecContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	// Older releases recorded fewer migrations. Remove the ones they did not
	// have, along with the objects only they created.
	if version < 11 {
		if _, err := store.DB().ExecContext(t.Context(), "ALTER TABLE attachments DROP COLUMN content_sha256"); err != nil {
			t.Fatal(err)
		}
	}
	if version < 10 {
		if _, err := store.DB().ExecContext(t.Context(), "ALTER TABLE messages DROP COLUMN text_body_derived"); err != nil {
			t.Fatal(err)
		}
	}
	if version < 9 {
		if _, err := store.DB().ExecContext(t.Context(), "DROP TABLE IF EXISTS web_session_revoked"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB().ExecContext(t.Context(), "DELETE FROM schema_migrations WHERE version > ?", version); err != nil {
		t.Fatal(err)
	}
	if version < 8 {
		if _, err := store.DB().ExecContext(t.Context(), "DROP INDEX IF EXISTS idx_send_idempotency_active_draft"); err != nil {
			t.Fatal(err)
		}
	}
	// A snapshot is a plain non-WAL file. Switch the copy to the rollback
	// journal mode a VACUUM INTO snapshot has.
	if _, err := store.DB().ExecContext(t.Context(), "PRAGMA journal_mode = DELETE"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := files.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.VerifySnapshotReadOnly(t.Context(), path); err != nil {
		t.Fatalf("synthetic v%d snapshot rejected before the command: %v", version, err)
	}
	return dir, cipher, sessions, cookie
}

func fileDigest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func assertNoSidecars(t *testing.T, path string) {
	t.Helper()
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected sidecar %s%s", filepath.Base(path), suffix)
		}
	}
}

func snapshotVersion(t *testing.T, path string) int {
	t.Helper()
	store, err := db.OpenReadOnly(t.Context(), path)
	if err != nil {
		t.Fatalf("open snapshot read-only: %v", err)
	}
	defer store.Close()
	var version int
	if err := store.DB().QueryRowContext(t.Context(), "SELECT MAX(version) FROM schema_migrations").Scan(&version); err != nil {
		t.Fatalf("read version: %v", err)
	}
	return version
}

// A wrong master key must leave a restored snapshot exactly as it was. The
// command used to open the database through the server's path first, which
// switched the file to WAL and applied the new migration before the key was
// checked, so even a refused run rewrote the file and made it fail the
// read-only snapshot verification.
func TestRevokeSessionsWrongKeyLeavesSnapshotUntouched(t *testing.T) {
	for _, version := range []int{7, 8} {
		dir, cipher, _, _ := offlineSnapshot(t, version)
		path := filepath.Join(dir, "db", "mailhub.sqlite")
		before := fileDigest(t, path)
		other, err := crypto.New([]byte(strings.Repeat("x", 32)))
		if err != nil {
			t.Fatal(err)
		}
		if err := revokeOfflineSessions(t.Context(), dir, other, "admin"); err == nil {
			t.Fatalf("v%d: wrong key accepted", version)
		}
		if after := fileDigest(t, path); after != before {
			t.Errorf("v%d: snapshot bytes changed after a refused run", version)
		}
		assertNoSidecars(t, path)
		if got := snapshotVersion(t, path); got != version {
			t.Errorf("v%d: version changed to %d", version, got)
		}
		if err := db.VerifySnapshotReadOnly(t.Context(), path); err != nil {
			t.Errorf("v%d: snapshot no longer verifies: %v", version, err)
		}
		// The state is bound to the administrator as well as to the key.
		if err := revokeOfflineSessions(t.Context(), dir, cipher, "someone-else"); err == nil {
			t.Errorf("v%d: wrong administrator accepted", version)
		}
		if after := fileDigest(t, path); after != before {
			t.Errorf("v%d: snapshot bytes changed after a refused run", version)
		}
		assertNoSidecars(t, path)
	}
}

// A database no server has started on holds no session to revoke. The
// command refuses it instead of initializing the state itself.
func TestRevokeSessionsRefusesUninitializedSnapshot(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "db"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "db", "mailhub.sqlite")
	store, err := db.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// SQLite removes its WAL files when the last connection closes. Remove
	// any that remain so the file is a standalone snapshot.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	before := fileDigest(t, path)
	cipher, err := crypto.New([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := revokeOfflineSessions(t.Context(), dir, cipher, "admin"); !errors.Is(err, db.ErrAuthenticatorUninitialized) {
		t.Fatalf("got %v, want ErrAuthenticatorUninitialized", err)
	}
	if after := fileDigest(t, path); after != before {
		t.Error("snapshot bytes changed after a refused run")
	}
	assertNoSidecars(t, path)
}

// A successful run rotates the epoch and nothing else: the snapshot keeps its
// schema version and stays a standalone file that still verifies read-only.
func TestRevokeSessionsKeepsSnapshotVerifiable(t *testing.T) {
	for _, version := range []int{7, 8, 9, 10} {
		dir, cipher, sessions, cookie := offlineSnapshot(t, version)
		path := filepath.Join(dir, "db", "mailhub.sqlite")
		if err := revokeOfflineSessions(t.Context(), dir, cipher, "admin"); err != nil {
			t.Fatalf("v%d: revoke: %v", version, err)
		}
		assertNoSidecars(t, path)
		if got := snapshotVersion(t, path); got != version {
			t.Errorf("v%d: version changed to %d", version, got)
		}
		if err := db.VerifySnapshotReadOnly(t.Context(), path); err != nil {
			t.Errorf("v%d: snapshot no longer verifies: %v", version, err)
		}
		if got := sessionStatus(t, dir, cipher, sessions, cookie); got != 401 {
			t.Errorf("v%d: old session got %d want 401", version, got)
		}
	}
}
