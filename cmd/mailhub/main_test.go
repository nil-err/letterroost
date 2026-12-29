package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/storage"
)

func TestCLIVersionAndImportMbox(t *testing.T) {
	var out, errOut bytes.Buffer

	// version subcommand
	if code := run([]string{"version"}, &out, &errOut); code != 0 {
		t.Fatalf("version exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "mailhub ") || !strings.Contains(out.String(), "LetterRoost") {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	// missing flags fails with exit code 2
	out.Reset()
	errOut.Reset()
	if code := run([]string{"import-mbox"}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 on missing flags, got %d", code)
	}

	// import-mbox dry-run & live run
	srcDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	repJSON := filepath.Join(t.TempDir(), "report.json")
	repMD := filepath.Join(t.TempDir(), "report.md")

	mboxPath := filepath.Join(srcDir, "example.org.sbd", "2026.sbd", "2026-12")
	if err := os.MkdirAll(filepath.Dir(mboxPath), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sample := "From - Tue Dec  8 08:00:00 2026\nMessage-ID: <cli-1@sample.test>\nFrom: a@example.com\nTo: owner@example.org\nSubject: CLI Test\nDate: Tue, 08 Dec 2026 08:00:00 +0000\n\nSynthetic CLI test.\n\n"
	if err := os.WriteFile(mboxPath, []byte(sample), 0o640); err != nil {
		t.Fatalf("write mbox: %v", err)
	}

	out.Reset()
	errOut.Reset()
	code := run([]string{
		"import-mbox",
		"--account-root", "WorkMail=WorkMail", "--account-root", "example.org=example.org", "--source", srcDir,
		"--data-dir", dataDir,
		"--dry-run",
		"--report-json", repJSON,
		"--report-md", repMD,
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("import-mbox dry-run exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "[DRY-RUN]") || !strings.Contains(out.String(), "verified=true") {
		t.Fatalf("unexpected dry-run stdout: %q", out.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{
		"import-mbox",
		"--account-root", "WorkMail=WorkMail", "--account-root", "example.org=example.org", "--source", srcDir,
		"--data-dir", dataDir,
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("import-mbox live exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "[LIVE]") || !strings.Contains(out.String(), "newly_archived=1") {
		t.Fatalf("unexpected live stdout: %q", out.String())
	}
}

func TestCLIImportSameMessageIDDifferentContentPreservesBothOriginals(t *testing.T) {
	// P1-3 Regression: Messages sharing the same Message-ID with different raw bytes (e.g. Inbox vs Sent
	// or a modified variant in Collect) MUST ALL be preserved as separate archive originals, never swallowed!
	srcDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")

	rawInbox := "Received: from mx.corp.test; Wed, 15 May 2024 09:30:01 +0800\r\n" +
		"Message-ID: <shared-msgid-42@corp.test>\r\n" +
		"From: eng@office.example.org\r\n" +
		"To: eng@office.example.org\r\n" +
		"Subject: Same Message-ID Test\r\n" +
		"Date: Wed, 15 May 2024 09:30:00 +0800\r\n\r\n" +
		"Inbox received copy with MTA Received header.\r\n"

	rawSent := "Message-ID: <shared-msgid-42@corp.test>\r\n" +
		"From: eng@office.example.org\r\n" +
		"To: eng@office.example.org\r\n" +
		"Subject: Same Message-ID Test\r\n" +
		"Date: Wed, 15 May 2024 09:30:00 +0800\r\n\r\n" +
		"Sent copy without Received header.\r\n"

	rawCollectVariant := "Message-ID: <shared-msgid-42@corp.test>\r\n" +
		"From: eng@office.example.org\r\n" +
		"To: eng@office.example.org\r\n" +
		"Subject: Same Message-ID Test\r\n" +
		"Date: Wed, 15 May 2024 09:30:00 +0800\r\n\r\n" +
		"Distinct third variant stored only in Collect.\r\n"

	writeMbox := func(relPath string, entries ...string) {
		t.Helper()
		full := filepath.Join(srcDir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		var b bytes.Buffer
		for _, e := range entries {
			b.WriteString("From - Wed May 15 09:30:00 2024\n")
			b.WriteString(e)
			b.WriteString("\n")
		}
		if err := os.WriteFile(full, b.Bytes(), 0o640); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	writeMbox("WorkMail.sbd/2024.sbd/2024-05", rawInbox)
	writeMbox("WorkMail.sbd/Sent", rawSent)
	// Collect contains exact duplicate of rawInbox (must cross-link) + distinct rawCollectVariant (must backfill!).
	writeMbox("Collect", rawInbox, rawCollectVariant)

	var out, errOut bytes.Buffer
	code := run([]string{"import-mbox", "--account-root", "WorkMail=WorkMail", "--account-root", "example.org=example.org", "--source", srcDir, "--data-dir", dataDir}, &out, &errOut)
	if code != 0 {
		t.Fatalf("import-mbox exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "source=4 newly_archived=3 cross_folder_linked=1 duplicates_skipped=0 orphan_backfilled=1") ||
		!strings.Contains(out.String(), "verified=true") {
		t.Fatalf("unexpected CLI summary: %q", out.String())
	}

	ctx := context.Background()
	store, err := db.OpenReadOnly(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer store.Close()

	mgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	shaOf := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}

	// Verify ALL 3 distinct originals landed with exact SHA-256 and expected paths.
	mInbox, err := db.FindMessageBySHA256(ctx, store.DB(), shaOf(rawInbox))
	if err != nil || mInbox.IsSent || !strings.HasPrefix(mInbox.ArchiveRelPath, "archive/WorkMail/2024/2024-05/") {
		t.Fatalf("inbox original missing or misplaced: %+v err=%v", mInbox, err)
	}
	mSent, err := db.FindMessageBySHA256(ctx, store.DB(), shaOf(rawSent))
	if err != nil || !mSent.IsSent || !strings.HasPrefix(mSent.ArchiveRelPath, "archive/WorkMail/Sent/2024/2024-05/") {
		t.Fatalf("sent original swallowed or misplaced: %+v err=%v", mSent, err)
	}
	mVariant, err := db.FindMessageBySHA256(ctx, store.DB(), shaOf(rawCollectVariant))
	if err != nil || mVariant.ID == mInbox.ID || mVariant.ID == mSent.ID {
		t.Fatalf("collect variant swallowed or mis-linked: %+v err=%v", mVariant, err)
	}

	for _, m := range []*db.Message{mInbox, mSent, mVariant} {
		if err := mgr.VerifyArchive(m.ArchiveRelPath, m.ContentSHA256, m.RawSize); err != nil {
			t.Fatalf("VerifyArchive failed for %s: %v", m.ArchiveRelPath, err)
		}
	}

	// Collect must link exactly 2 messages (mInbox and mVariant), NOT conflate mVariant into mInbox or mSent.
	collectMsgs, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{FolderPath: "Collect"})
	if err != nil || len(collectMsgs) != 2 {
		t.Fatalf("expected 2 distinct messages in Collect, got %d err=%v", len(collectMsgs), err)
	}
}

func TestServePositionalArguments(t *testing.T) {
	// Stop even a regressed ordinary server at configuration validation.
	t.Setenv("LETTERROOST_MASTER_KEY", "")
	t.Setenv("MAILHUB_MASTER_KEY", "")
	root := t.TempDir()
	data := filepath.Join(root, "archive")
	t.Setenv("MAILHUB_DATA_DIR", data)
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"ordinary-extra", []string{"--disable-sync", "stray"}, 2},
		{"terminator-extra", []string{"--", "stray"}, 2},
		{"removed-client-lab", []string{"--client-lab"}, 2},
		{"removed-client-personal", []string{"--client-personal", "a"}, 2},
		{"ordinary", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := runServe(tc.args, io.Discard, &stderr)
			if code != tc.want || (code == 1 && !strings.Contains(stderr.String(), "MAILHUB_MASTER_KEY is required")) {
				t.Errorf("serve exit=%d want %d, stderr=%s", code, tc.want, stderr.String())
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
				t.Fatalf("unexpected data directory activity: %v, %v", entries, err)
			}
		})
	}
}

func TestLetterRoostEnvFallback(t *testing.T) {
	t.Setenv("MAILHUB_LISTEN_ADDR", "127.0.0.1:9001")
	t.Setenv("LETTERROOST_LISTEN_ADDR", "")
	t.Setenv("MAILHUB_ADMIN_USER", "legacy-admin")
	t.Setenv("LETTERROOST_ADMIN_USER", "lr-admin")
	t.Setenv("MAILHUB_WEBHOOK_ALLOW_PRIVATE", "false")
	t.Setenv("LETTERROOST_WEBHOOK_ALLOW_PRIVATE", "true")

	opts := loadServeOptionsFromEnv()
	if opts.ListenAddr != "127.0.0.1:9001" {
		t.Fatalf("expected MAILHUB fallback listen addr, got %q", opts.ListenAddr)
	}
	if opts.AdminUser != "lr-admin" {
		t.Fatalf("expected LETTERROOST_ADMIN_USER to override MAILHUB_ADMIN_USER, got %q", opts.AdminUser)
	}
	if !opts.WebhookAllowPrivate {
		t.Fatalf("expected LETTERROOST_WEBHOOK_ALLOW_PRIVATE=true to override MAILHUB_WEBHOOK_ALLOW_PRIVATE=false")
	}
}

func TestCLIHashPasswordAndServeGracefulShutdown(t *testing.T) {
	// 1) hash-password via stdin produces valid Argon2id PHC string.
	var out, errOut bytes.Buffer
	code := runHashPassword(nil, strings.NewReader("my-secret-pass\n"), &out, &errOut)
	if code != 0 {
		t.Fatalf("hash-password exit=%d stderr=%s", code, errOut.String())
	}
	hash := strings.TrimSpace(out.String())
	if !strings.HasPrefix(hash, "$argon2id$v=19$") {
		t.Fatalf("unexpected argon2id hash output: %q", hash)
	}
	ok, err := auth.VerifyPassword("my-secret-pass", hash)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword failed for CLI hash: ok=%v err=%v", ok, err)
	}

	// 2) serve starts cleanly on ephemeral port, responds to /health, and shuts down gracefully on ctx cancel.
	keyB64, _ := crypto.GenerateKeyBase64()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan string, 1)
	doneCh := make(chan error, 1)
	var serveOut, serveErr bytes.Buffer

	go func() {
		doneCh <- serveWithContext(ctx, serveOptions{
			ListenAddr:        "127.0.0.1:0",
			DataDir:           filepath.Join(t.TempDir(), "data"),
			MasterKey:         keyB64,
			AdminUser:         "admin",
			AdminPasswordHash: hash,
			DisableSync:       true,
		}, &serveOut, &serveErr, func(addr string) {
			readyCh <- addr
		})
	}()

	var addr string
	select {
	case addr = <-readyCh:
	case err := <-doneCh:
		t.Fatalf("serveWithContext exited prematurely: %v (stderr=%s)", err, serveErr.String())
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for serve to listen")
	}

	testClient := &http.Client{Timeout: 5 * time.Second}
	defer testClient.CloseIdleConnections()

	resp, err := testClient.Get("http://" + addr + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /health, got %d", resp.StatusCode)
	}

	// The ordinary server has no device API, even on loopback with sync off.
	deviceResp, err := testClient.Get("http://" + addr + "/api/v1/accounts")
	if err != nil {
		t.Fatal(err)
	}
	deviceResp.Body.Close()
	if deviceResp.StatusCode != http.StatusNotFound {
		t.Fatalf("device API unexpectedly mounted: HTTP %d", deviceResp.StatusCode)
	}

	// Verify /mcp endpoint is mounted and requires Bearer PAT authentication (401 without token).
	mcpResp, err := testClient.Post("http://"+addr+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	_, _ = io.Copy(io.Discard, mcpResp.Body)
	_ = mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /mcp, got %d", mcpResp.StatusCode)
	}
	testClient.CloseIdleConnections()

	cancel()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("graceful shutdown returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for graceful shutdown")
	}
}

func TestWebhookTimeout(t *testing.T) {
	for input, want := range map[string]time.Duration{"": 30, "bad": 30, "10s": 30, "20s": 20, "45s": 45, "1m": 60, "61s": 30} {
		t.Setenv("MAILHUB_WEBHOOK_TIMEOUT", "")
		t.Setenv("LETTERROOST_WEBHOOK_TIMEOUT", input)
		if got := loadServeOptionsFromEnv().WebhookTimeout; got != want*time.Second {
			t.Errorf("%q: got %s, want %ds", input, got, want)
		}
	}
}
