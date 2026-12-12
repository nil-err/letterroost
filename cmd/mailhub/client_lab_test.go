package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/storage"
)

func TestClientLabBoundary(t *testing.T) {
	if loadServeOptionsFromEnv().ClientLab {
		t.Fatal("lab must require explicit CLI opt-in")
	}
	for _, addr := range []string{"0.0.0.0:80", "[::]:80", ":80", "localhost:80", "192.0.2.1:80", "[::1%eth0]:80", "127.0.0.1:http"} {
		if _, err := labAddress(addr); err == nil {
			t.Fatalf("accepted %s", addr)
		}
	}
	for _, addr := range []string{"127.0.0.1:0", "[::1]:443"} {
		if _, err := labAddress(addr); err != nil {
			t.Fatal(err)
		}
	}
	const host = "127.0.0.1:4433"
	h := labHandler(host, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, tc := range []struct {
		path, peer, authority, proxy string
		want                         int
	}{
		{"/health", "127.0.0.1:3", host, "", 204},
		{"/api/v1/accounts", "192.0.2.1:3", host, "", 403},
		{"/oauth/token", "127.0.0.1:3", "other.invalid", "", 403},
		{"/client-web/decision", "127.0.0.1:3", host, "X-Forwarded-Host", 403},
		{"/api/auth/login", "127.0.0.1:3", host, "X-Forwarded-For", 403},
		{"/api/compose/send", "127.0.0.1:3", host, "", 404},
		{"/mcp", "127.0.0.1:3", host, "", 404},
	} {
		r := httptest.NewRequest("GET", "https://"+tc.authority+tc.path, nil)
		r.RemoteAddr = tc.peer
		if tc.proxy != "" {
			r.Header.Set(tc.proxy, "other.invalid")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%+v got %d", tc, w.Code)
		}
	}
}

// Only seed a synthetic mailbox and message. The independent process must
// obtain every session, grant and cursor over the wire.
func TestClientLabProcess(t *testing.T) {
	bin := os.Getenv("LETTERROOST_LAB_BINARY")
	if bin == "" {
		t.Skip("set LETTERROOST_LAB_BINARY to a locally built absolute binary path")
	}
	if !filepath.IsAbs(bin) {
		t.Fatal("absolute binary path required")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	dir := filepath.Join(root, "live")
	key, err := crypto.GenerateKeyBase64()
	must(err)
	raw, err := crypto.ParseKey(key)
	must(err)
	cipher, err := crypto.New(raw)
	must(err)
	encrypted, err := cipher.EncryptCredentials(&crypto.AccountCredentials{Username: "lab@example.invalid"})
	must(err)
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(dir, "db", "mailhub.sqlite"))
	must(err)
	defer store.Close()
	files, err := storage.NewManager(dir)
	must(err)
	defer files.Close()
	must(db.CreateAccount(ctx, store.DB(), &db.Account{ID: "lab", Name: "Synthetic", Email: "lab@example.invalid", EncryptedCredentials: encrypted}))
	must(db.CreateIdentity(ctx, store.DB(), &db.AccountIdentity{ID: "ilab", AccountID: "lab", Email: "lab@example.invalid"}))
	msg := "From: sender@example.invalid\r\nTo: lab@example.invalid\r\nSubject: Snapshot\r\n\r\nSynthetic body\r\n"
	_, err = archive.NewEngine(store, files).IngestLocal(ctx, archive.IngestRequest{AccountID: "lab", Raw: strings.NewReader(msg), Category: storage.CategoryNormal, SkipWebhook: true, SkipTriage: true})
	must(err)
	must(files.Close())
	must(store.Close())
	cmd := exec.CommandContext(ctx, "python3", "-I", "testdata/client_lab.py", bin, root)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "TMPDIR=" + root, "MAILHUB_MASTER_KEY=" + key}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	must(cmd.Run())
}
