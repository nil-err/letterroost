package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/storage"
)

func TestCLIBackupDB(t *testing.T) {
	t.Setenv("MAILHUB_DATA_DIR", "")

	var out, errOut bytes.Buffer
	if code := run([]string{"backup-db"}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 without --data-dir, got %d (stderr=%s)", code, errOut.String())
	}

	dataDir := t.TempDir()
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()

	// Invalid --keep 0 must return exit 2.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"backup-db", "--data-dir", dataDir, "--keep", "0"}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 for --keep 0, got %d", code)
	}

	// Path traversal in --output must fail with exit 1.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"backup-db", "--data-dir", dataDir, "--output", "../escape.sqlite"}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 for path traversal --output, got %d (stderr=%s)", code, errOut.String())
	}

	// Managed backups + rotation via CLI.
	for i := 0; i < 3; i++ {
		out.Reset()
		errOut.Reset()
		code := run([]string{"backup-db", "--data-dir", dataDir, "--keep", "2"}, &out, &errOut)
		if code != 0 {
			t.Fatalf("backup-db run #%d failed exit=%d stderr=%s", i, code, errOut.String())
		}
		if !strings.Contains(out.String(), "integrity=ok") {
			t.Fatalf("unexpected backup-db stdout: %q", out.String())
		}
	}

	snaps, err := os.ReadDir(filepath.Join(dataDir, "db", "snapshots"))
	if err != nil {
		t.Fatalf("read snapshots dir: %v", err)
	}
	if len(snaps) != 2 {
		t.Fatalf("expected exactly 2 retained snapshots with --keep 2, got %d", len(snaps))
	}

	// Explicit --output path.
	customOut := filepath.Join(t.TempDir(), "manual-snap.sqlite")
	out.Reset()
	errOut.Reset()
	if code := run([]string{"backup-db", "--data-dir", dataDir, "--output", customOut}, &out, &errOut); code != 0 {
		t.Fatalf("backup-db --output failed exit=%d stderr=%s", code, errOut.String())
	}
	if err := db.VerifySnapshotReadOnly(ctx, customOut); err != nil {
		t.Fatalf("VerifySnapshotReadOnly custom output: %v", err)
	}
}

func TestCLIBackupDBOutDirAndEnvVars(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()

	envOutDir := filepath.Join(t.TempDir(), "env-backups")
	t.Setenv("MAILHUB_DATA_DIR", dataDir)
	t.Setenv("MAILHUB_BACKUP_DIR", envOutDir)
	t.Setenv("MAILHUB_BACKUP_KEEP", "1")

	var out, errOut bytes.Buffer
	for i := 0; i < 2; i++ {
		out.Reset()
		errOut.Reset()
		if code := run([]string{"backup-db"}, &out, &errOut); code != 0 {
			t.Fatalf("backup-db env run #%d exit=%d stderr=%s", i, code, errOut.String())
		}
		if !strings.Contains(out.String(), envOutDir) || !strings.Contains(out.String(), "integrity=ok") {
			t.Fatalf("unexpected stdout: %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	snaps, err := os.ReadDir(envOutDir)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("expected exactly 1 retained snapshot with MAILHUB_BACKUP_KEEP=1, got len=%d err=%v", len(snaps), err)
	}

	// Explicit --output overrides MAILHUB_BACKUP_DIR env cleanly.
	explicitFile := filepath.Join(t.TempDir(), "explicit.sqlite")
	out.Reset()
	errOut.Reset()
	if code := run([]string{"backup-db", "--output", explicitFile}, &out, &errOut); code != 0 {
		t.Fatalf("backup-db --output with MAILHUB_BACKUP_DIR env failed exit=%d stderr=%s", code, errOut.String())
	}
	if err := db.VerifySnapshotReadOnly(ctx, explicitFile); err != nil {
		t.Fatalf("VerifySnapshotReadOnly explicit: %v", err)
	}

	// Explicit --output + --out-dir together must fail with exit 2.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"backup-db", "--output", explicitFile, "--out-dir", envOutDir}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 when both --output and --out-dir are passed, got %d", code)
	}

	// Invalid MAILHUB_BACKUP_KEEP must fail with exit 2.
	t.Setenv("MAILHUB_BACKUP_KEEP", "notanint")
	out.Reset()
	errOut.Reset()
	if code := run([]string{"backup-db"}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 for invalid MAILHUB_BACKUP_KEEP, got %d", code)
	}
}

func TestCLIBackupDBRefusesExistingOutputUnlessOverwrite(t *testing.T) {
	t.Setenv("MAILHUB_DATA_DIR", "")
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	dest := filepath.Join(t.TempDir(), "existing.sqlite")
	const marker = "original output"
	if err := os.WriteFile(dest, []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"backup-db", "--data-dir", dataDir, "--output", dest}
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	contents, err := os.ReadFile(dest)
	if code != 1 || !strings.Contains(stderr.String(), "already exists") || err != nil || string(contents) != marker {
		t.Fatalf("existing output was not protected: exit=%d unchanged=%t stderr=%q read=%v", code, string(contents) == marker, stderr.String(), err)
	}
	if code := run(append(args, "--overwrite"), &stdout, &stderr); code != 0 {
		t.Fatalf("explicit overwrite exit=%d: %s", code, stderr.String())
	}
	if err := db.VerifySnapshotReadOnly(ctx, dest); err != nil {
		t.Fatal(err)
	}
}

func TestCLIHealthcheck(t *testing.T) {
	// Ensure HTTP_PROXY cannot break localhost healthchecks.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")

	var out, errOut bytes.Buffer

	// Invalid args -> exit 2.
	if code := run([]string{"healthcheck", "--url", "ftp://127.0.0.1/health"}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 on invalid scheme, got %d", code)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"healthcheck", "--timeout", "0s"}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 on zero timeout, got %d", code)
	}

	// 1) Healthy 200 {"status":"ok"} -> exit 0.
	healthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	defer healthySrv.Close()

	out.Reset()
	errOut.Reset()
	if code := run([]string{"healthcheck", "--url", healthySrv.URL + "/health", "--timeout", "2s"}, &out, &errOut); code != 0 {
		t.Fatalf("healthy server failed exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "healthcheck ok") {
		t.Fatalf("unexpected healthy stdout: %q", out.String())
	}

	// 2) Non-200 status -> exit 1.
	unhealthyStatusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	defer unhealthyStatusSrv.Close()

	out.Reset()
	errOut.Reset()
	if code := run([]string{"healthcheck", "--url", unhealthyStatusSrv.URL + "/health"}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 for 503, got %d", code)
	}

	// 3) 200 with non-ok JSON status -> exit 1.
	badStatusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"status":"degraded"}`)
	}))
	defer badStatusSrv.Close()

	out.Reset()
	errOut.Reset()
	if code := run([]string{"healthcheck", "--url", badStatusSrv.URL + "/health"}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 for degraded status, got %d", code)
	}

	// 4) 200 with malformed JSON -> exit 1.
	badJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `<html>ok</html>`)
	}))
	defer badJSONSrv.Close()

	out.Reset()
	errOut.Reset()
	if code := run([]string{"healthcheck", "--url", badJSONSrv.URL + "/health"}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 for non-JSON body, got %d", code)
	}

	// 5) 302 redirect must NOT be followed as healthy -> exit 1.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, healthySrv.URL+"/health", http.StatusFound)
	}))
	defer redirSrv.Close()

	out.Reset()
	errOut.Reset()
	if code := run([]string{"healthcheck", "--url", redirSrv.URL + "/health"}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 on 302 redirect, got %d", code)
	}

	// 6) Timeout exceeded -> exit 1.
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	defer slowSrv.Close()

	out.Reset()
	errOut.Reset()
	if code := run([]string{"healthcheck", "--url", slowSrv.URL + "/health", "--timeout", "80ms"}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 on timeout, got %d", code)
	}

	// 7) Integration with real serveWithContext /health endpoint.
	keyB64, _ := crypto.GenerateKeyBase64()
	passHash, _ := auth.HashPasswordWithParams("health-pass", auth.Argon2Params{
		Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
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
			AdminPasswordHash: passHash,
			DisableSync:       true,
		}, &serveOut, &serveErr, func(addr string) {
			readyCh <- addr
		})
	}()

	var addr string
	select {
	case addr = <-readyCh:
	case err := <-doneCh:
		t.Fatalf("serve exited early: %v (stderr=%s)", err, serveErr.String())
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for serve")
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"healthcheck", "--url", "http://" + addr + "/health", "--timeout", "3s"}, &out, &errOut); code != 0 {
		t.Fatalf("healthcheck against live serve failed exit=%d stderr=%s", code, errOut.String())
	}

	cancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("serve shutdown error: %v", err)
	}
}

func TestCLIRebuildCollectionsEndToEndRestore(t *testing.T) {
	t.Setenv("MAILHUB_DATA_DIR", "")
	ctx := context.Background()

	// 1) Seed a realistic live LetterRoost data directory (DB + archive/ + collections/).
	liveDir := filepath.Join(t.TempDir(), "live")
	liveStorage, err := storage.NewManager(liveDir)
	if err != nil {
		t.Fatalf("NewManager live: %v", err)
	}
	defer liveStorage.Close()

	liveStore, err := db.Open(ctx, filepath.Join(liveDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("Open live db: %v", err)
	}
	defer liveStore.Close()

	engine := archive.NewEngine(liveStore, liveStorage)

	accQQ := &db.Account{Name: "QQMail", Email: "owner@qq.test", ProviderType: "qqmail", Sensitivity: db.SensitivityPersonal, ArchiveTrigger: db.ArchiveTriggerManual, RemoteRemoveMode: db.RemoteRemoveModeExpunge}
	accSchool := &db.Account{Name: "School", Email: "student@school.test", ProviderType: "school", Sensitivity: db.SensitivityPersonal, ArchiveTrigger: db.ArchiveTriggerManual, RemoteRemoveMode: db.RemoteRemoveModeExpunge}
	for _, acc := range []*db.Account{accQQ, accSchool} {
		if err := db.CreateAccount(ctx, liveStore.DB(), acc); err != nil {
			t.Fatalf("CreateAccount %s: %v", acc.Name, err)
		}
	}

	ing1, err := engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: accQQ.ID,
		Raw:       strings.NewReader("Message-ID: <restore-1@qq.test>\r\nFrom: bank@example.com\r\nTo: owner@qq.test\r\nSubject: Invoice 001\r\nDate: Tue, 08 Dec 2026 08:00:00 +0000\r\n\r\nSynthetic invoice body.\r\n"),
	})
	if err != nil {
		t.Fatalf("IngestLocal 1: %v", err)
	}
	ing2, err := engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: accSchool.ID,
		Raw:       strings.NewReader("Message-ID: <restore-2@school.test>\r\nFrom: prof@school.test\r\nTo: student@school.test\r\nSubject: Paper Review\r\nDate: Tue, 08 Dec 2026 09:00:00 +0000\r\n\r\nSynthetic paper review body.\r\n"),
	})
	if err != nil {
		t.Fatalf("IngestLocal 2: %v", err)
	}
	ing3, err := engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: accQQ.ID,
		Raw:       strings.NewReader("Message-ID: <restore-3@qq.test>\r\nFrom: news@example.com\r\nTo: owner@qq.test\r\nSubject: Plain Archive Only\r\nDate: Tue, 08 Dec 2026 10:00:00 +0000\r\n\r\nArchived without collection.\r\n"),
	})
	if err != nil {
		t.Fatalf("IngestLocal 3: %v", err)
	}

	item1, err := engine.CopyToFolder(ctx, ing1.Message.ID, "Collect", "follow up")
	if err != nil {
		t.Fatalf("CopyToFolder Collect: %v", err)
	}
	item2, err := engine.CopyToFolder(ctx, ing1.Message.ID, "QQMail 分类/财务", "invoice")
	if err != nil {
		t.Fatalf("CopyToFolder QQMail 分类/财务: %v", err)
	}
	item3, err := engine.CopyToFolder(ctx, ing2.Message.ID, "School 分类/学术论文", "paper")
	if err != nil {
		t.Fatalf("CopyToFolder School 分类/学术论文: %v", err)
	}

	// 2) Create a hot SQLite snapshot using backup-db CLI.
	snapPath := filepath.Join(t.TempDir(), "mailhub-snap.sqlite")
	var out, errOut bytes.Buffer
	if code := run([]string{"backup-db", "--data-dir", liveDir, "--output", snapPath}, &out, &errOut); code != 0 {
		t.Fatalf("backup-db failed exit=%d stderr=%s", code, errOut.String())
	}

	// 3) Simulate tiered restore into a clean directory: ONLY db snapshot + archive/ (NO collections/!).
	restoreDir := filepath.Join(t.TempDir(), "restored")
	if err := os.MkdirAll(filepath.Join(restoreDir, "db"), 0o750); err != nil {
		t.Fatalf("mkdir restore db: %v", err)
	}
	copyFileBytes(t, snapPath, filepath.Join(restoreDir, "db", "mailhub.sqlite"))
	copyDirTree(t, filepath.Join(liveDir, "archive"), filepath.Join(restoreDir, "archive"))

	// 4) Dry-run must verify everything cleanly WITHOUT creating collections/.
	out.Reset()
	errOut.Reset()
	code := run([]string{"rebuild-collections", "--data-dir", restoreDir, "--dry-run", "--verify-all-archives"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("rebuild-collections --dry-run failed exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "[DRY-RUN]") ||
		!strings.Contains(out.String(), "total_items=3 verified_archives=3 all_archives_checked=3 created=3 existing=0 failed=0") {
		t.Fatalf("unexpected dry-run summary: %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(restoreDir, "collections")); !os.IsNotExist(err) {
		t.Fatalf("dry-run must NOT create collections/ dir, stat err=%v", err)
	}

	// 5) Live rebuild must recreate all 3 hard links in collections/ pointing to archive/ inodes.
	out.Reset()
	errOut.Reset()
	code = run([]string{"rebuild-collections", "--data-dir", restoreDir, "--verify-all-archives"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("rebuild-collections live failed exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "[LIVE]") ||
		!strings.Contains(out.String(), "total_items=3 verified_archives=3 all_archives_checked=3 created=3 existing=0 failed=0") {
		t.Fatalf("unexpected live summary: %q", out.String())
	}

	expectedLinks := []struct {
		archiveRel    string
		collectionRel string
	}{
		{ing1.Message.ArchiveRelPath, item1.CollectionRelPath},
		{ing1.Message.ArchiveRelPath, item2.CollectionRelPath},
		{ing2.Message.ArchiveRelPath, item3.CollectionRelPath},
	}
	for _, pair := range expectedLinks {
		archInfo, err := os.Stat(filepath.Join(restoreDir, filepath.FromSlash(pair.archiveRel)))
		if err != nil {
			t.Fatalf("stat restored archive %s: %v", pair.archiveRel, err)
		}
		colInfo, err := os.Stat(filepath.Join(restoreDir, filepath.FromSlash(pair.collectionRel)))
		if err != nil {
			t.Fatalf("stat rebuilt collection link %s: %v", pair.collectionRel, err)
		}
		if !os.SameFile(archInfo, colInfo) {
			t.Fatalf("rebuilt collection %s is not hard-linked to archive %s", pair.collectionRel, pair.archiveRel)
		}
	}

	// 6) Idempotent second run reports created=0 existing=3 failed=0.
	out.Reset()
	errOut.Reset()
	code = run([]string{"rebuild-collections", "--data-dir", restoreDir}, &out, &errOut)
	if code != 0 {
		t.Fatalf("idempotent rebuild failed exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "total_items=3 verified_archives=3 created=0 existing=3 failed=0") {
		t.Fatalf("unexpected idempotent summary: %q", out.String())
	}

	// 7) Tampering with a non-collection archive original must be caught by --verify-all-archives.
	nonColArchive := filepath.Join(restoreDir, filepath.FromSlash(ing3.Message.ArchiveRelPath))
	origNonCol, err := os.ReadFile(nonColArchive)
	if err != nil {
		t.Fatalf("read non-col archive: %v", err)
	}
	tampered := append([]byte(nil), origNonCol...)
	tampered[len(tampered)-1] ^= 0x01
	if err := os.WriteFile(nonColArchive, tampered, 0o640); err != nil {
		t.Fatalf("tamper non-col archive: %v", err)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"rebuild-collections", "--data-dir", restoreDir, "--verify-all-archives"}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 on tampered non-collection archive with --verify-all-archives, got %d", code)
	}
	if !strings.Contains(errOut.String(), "archive-audit") {
		t.Fatalf("expected archive-audit error in stderr, got %q", errOut.String())
	}
	// Restore non-col archive.
	if err := os.WriteFile(nonColArchive, origNonCol, 0o640); err != nil {
		t.Fatalf("restore non-col archive: %v", err)
	}

	// 8) Tampering with a collection-referenced archive original must fail even without --verify-all-archives.
	colArchive := filepath.Join(restoreDir, filepath.FromSlash(ing2.Message.ArchiveRelPath))
	origCol, err := os.ReadFile(colArchive)
	if err != nil {
		t.Fatalf("read col archive: %v", err)
	}
	badCol := append([]byte(nil), origCol...)
	badCol[0] ^= 0x01
	if err := os.WriteFile(colArchive, badCol, 0o640); err != nil {
		t.Fatalf("tamper col archive: %v", err)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"rebuild-collections", "--data-dir", restoreDir}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 on tampered collection archive, got %d", code)
	}
	if !strings.Contains(errOut.String(), "digest mismatch") {
		t.Fatalf("expected digest mismatch error, got %q", errOut.String())
	}
	// Restore archive and test conflicting file in collections/.
	if err := os.WriteFile(colArchive, origCol, 0o640); err != nil {
		t.Fatalf("restore col archive: %v", err)
	}

	conflictColFile := filepath.Join(restoreDir, filepath.FromSlash(item3.CollectionRelPath))
	if err := os.Remove(conflictColFile); err != nil {
		t.Fatalf("remove col link: %v", err)
	}
	if err := os.WriteFile(conflictColFile, []byte("conflicting non-matching content"), 0o640); err != nil {
		t.Fatalf("write conflicting col file: %v", err)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"rebuild-collections", "--data-dir", restoreDir}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 on conflicting collection file, got %d", code)
	}
	if !strings.Contains(errOut.String(), "conflicts with different content") {
		t.Fatalf("expected conflict error in stderr, got %q", errOut.String())
	}
}

func TestCLIReparseDatesEndToEnd(t *testing.T) {
	t.Setenv("MAILHUB_DATA_DIR", "")
	ctx := context.Background()

	var out, errOut bytes.Buffer
	if code := run([]string{"reparse-dates"}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 without --data-dir, got %d (stderr=%s)", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"reparse-dates", "--data-dir", t.TempDir(), "extra"}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 on unexpected positional args, got %d (stderr=%s)", code, errOut.String())
	}

	dataDir := filepath.Join(t.TempDir(), "data")
	storageMgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer storageMgr.Close()

	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	engine := archive.NewEngine(store, storageMgr)
	acc := &db.Account{
		Name:             "Personal",
		Email:            "owner@example.com",
		ProviderType:     "generic",
		Sensitivity:      db.SensitivityPersonal,
		ArchiveTrigger:   db.ArchiveTriggerManual,
		RemoteRemoveMode: db.RemoteRemoveModeExpunge,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	rawRepairable := strings.Join([]string{
		"Message-ID: <reparse-1@example.com>",
		"From: secret-sender@example.com",
		"To: owner@example.com",
		"Subject: Confidential Synthetic Subject Alpha",
		"Date: 20 Oct 2025 19:13:08",
		"",
		"Confidential synthetic body text should never appear in CLI logs.",
	}, "\r\n") + "\r\n"

	rawMultiWarn := strings.Join([]string{
		"Message-ID: <reparse-2@example.com>",
		"From: billing@example.com",
		"To: Broken <<>> Display Name broken@example.com",
		"Subject: Multi Warning Synthetic Subject",
		"Date: 20 Nov 2025 19:46:59",
		"",
		"Body for multi-warning synthetic test.",
	}, "\r\n") + "\r\n"

	rawStillInvalid := strings.Join([]string{
		"Message-ID: <reparse-3@example.com>",
		"From: legacy@example.com",
		"To: owner@example.com",
		"Subject: Truly Bad Date",
		"Date: invalid-date-foo",
		"",
		"Still invalid date body.",
	}, "\r\n") + "\r\n"

	rawHealthy := strings.Join([]string{
		"Message-ID: <reparse-4@example.com>",
		"From: news@example.com",
		"To: owner@example.com",
		"Subject: Healthy RFC5322 Message",
		"Date: Tue, 08 Dec 2026 08:00:00 +0000",
		"",
		"Already valid date body.",
	}, "\r\n") + "\r\n"

	ing1, err := engine.IngestLocal(ctx, archive.IngestRequest{AccountID: acc.ID, Raw: strings.NewReader(rawRepairable)})
	if err != nil {
		t.Fatalf("IngestLocal 1: %v", err)
	}
	ing2, err := engine.IngestLocal(ctx, archive.IngestRequest{AccountID: acc.ID, Raw: strings.NewReader(rawMultiWarn)})
	if err != nil {
		t.Fatalf("IngestLocal 2: %v", err)
	}
	ing3, err := engine.IngestLocal(ctx, archive.IngestRequest{AccountID: acc.ID, Raw: strings.NewReader(rawStillInvalid)})
	if err != nil {
		t.Fatalf("IngestLocal 3: %v", err)
	}
	ing4, err := engine.IngestLocal(ctx, archive.IngestRequest{AccountID: acc.ID, Raw: strings.NewReader(rawHealthy)})
	if err != nil {
		t.Fatalf("IngestLocal 4: %v", err)
	}

	// Capture expected non-Date warning on msg2 (from malformed To header) before simulating legacy DB rows.
	origMsg2Warn := ing2.Message.ParseWarning
	if !strings.Contains(origMsg2Warn, "malformed To header") {
		t.Fatalf("expected malformed To header warning on msg2, got %q", origMsg2Warn)
	}

	oldDateStr := "2026-12-02T10:00:00.000000Z"
	oldUpdatedStr := "2026-12-02T10:00:00.000000Z"
	oldWarn1 := `unparseable Date header: "20 Oct 2025 19:13:08"`
	oldWarn2 := origMsg2Warn + `; unparseable Date header: "20 Nov 2025 19:46:59"`

	if _, err := store.DB().ExecContext(ctx,
		`UPDATE messages SET date_utc = ?, parse_warning = ?, updated_at = ? WHERE id = ?`,
		oldDateStr, oldWarn1, oldUpdatedStr, ing1.Message.ID,
	); err != nil {
		t.Fatalf("seed legacy msg1: %v", err)
	}
	if _, err := store.DB().ExecContext(ctx,
		`UPDATE messages SET date_utc = ?, parse_warning = ?, updated_at = ? WHERE id = ?`,
		oldDateStr, oldWarn2, oldUpdatedStr, ing2.Message.ID,
	); err != nil {
		t.Fatalf("seed legacy msg2: %v", err)
	}

	// Snapshot original .eml bytes and metadata for msg1 to verify immutability.
	msg1Abs := filepath.Join(dataDir, filepath.FromSlash(ing1.Message.ArchiveRelPath))
	origMsg1Bytes, err := os.ReadFile(msg1Abs)
	if err != nil {
		t.Fatalf("read msg1 archive: %v", err)
	}
	origMsg4, err := db.GetMessageByID(ctx, store.DB(), ing4.Message.ID)
	if err != nil {
		t.Fatalf("get msg4: %v", err)
	}

	// 1) Dry-run detects repairable rows, prints date/warning transitions without leaking private content,
	// and does NOT modify SQLite.
	out.Reset()
	errOut.Reset()
	t.Setenv("MAILHUB_DATA_DIR", dataDir)
	if code := run([]string{"reparse-dates", "--dry-run"}, &out, &errOut); code != 0 {
		t.Fatalf("reparse-dates --dry-run failed exit=%d stderr=%s", code, errOut.String())
	}
	dryOut := out.String()
	if !strings.Contains(dryOut, "[DRY-RUN]") ||
		!strings.Contains(dryOut, "candidates=3 updated=2 unchanged=1 failed=0") {
		t.Fatalf("unexpected dry-run summary: %q", dryOut)
	}
	if !strings.Contains(dryOut, ing1.Message.ID) ||
		!strings.Contains(dryOut, oldDateStr+" -> 2025-10-20T19:13:08.000000Z") ||
		!strings.Contains(dryOut, ing2.Message.ID) ||
		!strings.Contains(dryOut, oldDateStr+" -> 2025-11-20T19:46:59.000000Z") {
		t.Fatalf("dry-run output missing expected change lines: %q", dryOut)
	}
	for _, secret := range []string{"Confidential Synthetic Subject Alpha", "secret-sender@example.com", "Confidential synthetic body"} {
		if strings.Contains(dryOut, secret) {
			t.Fatalf("dry-run output must not leak private message content %q: %q", secret, dryOut)
		}
	}

	// Verify SQLite remained completely unmodified after dry-run.
	afterDry1, err := db.GetMessageByID(ctx, store.DB(), ing1.Message.ID)
	if err != nil {
		t.Fatalf("get msg1 after dry-run: %v", err)
	}
	if db.FormatTime(afterDry1.DateUTC) != oldDateStr || afterDry1.ParseWarning != oldWarn1 {
		t.Fatalf("dry-run mutated msg1: date=%s warn=%q", db.FormatTime(afterDry1.DateUTC), afterDry1.ParseWarning)
	}

	// 2) Live run repairs msg1 and msg2, preserves msg2's non-Date warning, leaves msg3/msg4 and .eml files untouched.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"reparse-dates", "--data-dir", dataDir}, &out, &errOut); code != 0 {
		t.Fatalf("reparse-dates live failed exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "[LIVE]") ||
		!strings.Contains(out.String(), "candidates=3 updated=2 unchanged=1 failed=0") {
		t.Fatalf("unexpected live summary: %q", out.String())
	}

	afterLive1, err := db.GetMessageByID(ctx, store.DB(), ing1.Message.ID)
	if err != nil {
		t.Fatalf("get msg1 after live: %v", err)
	}
	if got := db.FormatTime(afterLive1.DateUTC); got != "2025-10-20T19:13:08.000000Z" {
		t.Fatalf("msg1 date_utc = %q, want 2025-10-20T19:13:08.000000Z", got)
	}
	if afterLive1.ParseWarning != "" {
		t.Fatalf("msg1 parse_warning = %q, want empty", afterLive1.ParseWarning)
	}
	if db.FormatTime(afterLive1.UpdatedAt) == oldUpdatedStr {
		t.Fatalf("msg1 updated_at was not updated")
	}
	if afterLive1.ArchiveRelPath != ing1.Message.ArchiveRelPath {
		t.Fatalf("msg1 archive_rel_path changed: %q -> %q", ing1.Message.ArchiveRelPath, afterLive1.ArchiveRelPath)
	}

	afterLive2, err := db.GetMessageByID(ctx, store.DB(), ing2.Message.ID)
	if err != nil {
		t.Fatalf("get msg2 after live: %v", err)
	}
	if got := db.FormatTime(afterLive2.DateUTC); got != "2025-11-20T19:46:59.000000Z" {
		t.Fatalf("msg2 date_utc = %q, want 2025-11-20T19:46:59.000000Z", got)
	}
	if afterLive2.ParseWarning != origMsg2Warn {
		t.Fatalf("msg2 parse_warning = %q, want preserved non-Date warning %q", afterLive2.ParseWarning, origMsg2Warn)
	}

	afterLive3, err := db.GetMessageByID(ctx, store.DB(), ing3.Message.ID)
	if err != nil {
		t.Fatalf("get msg3 after live: %v", err)
	}
	if !strings.Contains(afterLive3.ParseWarning, "unparseable Date header") {
		t.Fatalf("msg3 invalid date warning unexpectedly changed: %q", afterLive3.ParseWarning)
	}

	afterLive4, err := db.GetMessageByID(ctx, store.DB(), ing4.Message.ID)
	if err != nil {
		t.Fatalf("get msg4 after live: %v", err)
	}
	if !afterLive4.UpdatedAt.Equal(origMsg4.UpdatedAt) || !afterLive4.DateUTC.Equal(origMsg4.DateUTC) {
		t.Fatalf("healthy msg4 was unexpectedly modified")
	}

	// Immutable .eml file must remain byte-for-byte identical.
	afterMsg1Bytes, err := os.ReadFile(msg1Abs)
	if err != nil || !bytes.Equal(afterMsg1Bytes, origMsg1Bytes) {
		t.Fatalf("archive .eml was unexpectedly modified (err=%v)", err)
	}

	// 3) Idempotent second run updates nothing (only genuinely unparseable msg3 remains as unchanged candidate).
	out.Reset()
	errOut.Reset()
	if code := run([]string{"reparse-dates", "--data-dir", dataDir}, &out, &errOut); code != 0 {
		t.Fatalf("idempotent reparse-dates failed exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "candidates=1 updated=0 unchanged=1 failed=0") {
		t.Fatalf("unexpected idempotent summary: %q", out.String())
	}

	// Delete msg3 to also verify the pure 0-candidate idempotent case.
	if _, err := store.DB().ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, ing3.Message.ID); err != nil {
		t.Fatalf("delete msg3: %v", err)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"reparse-dates", "--data-dir", dataDir}, &out, &errOut); code != 0 {
		t.Fatalf("zero-candidate reparse-dates failed exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "candidates=0 updated=0 unchanged=0 failed=0") {
		t.Fatalf("unexpected zero-candidate summary: %q", out.String())
	}

	// 4) Tampered .eml (same size, flipped bit -> SHA-256 mismatch) must fail closed, return non-zero,
	// and NOT modify the SQLite row.
	if _, err := store.DB().ExecContext(ctx,
		`UPDATE messages SET date_utc = ?, parse_warning = ?, updated_at = ? WHERE id = ?`,
		oldDateStr, oldWarn1, oldUpdatedStr, ing1.Message.ID,
	); err != nil {
		t.Fatalf("reset msg1 for tamper test: %v", err)
	}
	tampered := append([]byte(nil), origMsg1Bytes...)
	tampered[len(tampered)-2] ^= 0x01
	if err := os.WriteFile(msg1Abs, tampered, 0o640); err != nil {
		t.Fatalf("tamper msg1 archive: %v", err)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"reparse-dates", "--data-dir", dataDir}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 on tampered archive, got %d (stdout=%s stderr=%s)", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "candidates=1 updated=0 unchanged=0 failed=1") {
		t.Fatalf("unexpected tampered summary: %q", out.String())
	}
	if !strings.Contains(errOut.String(), "digest mismatch") {
		t.Fatalf("expected digest mismatch in stderr, got %q", errOut.String())
	}
	afterTamper1, err := db.GetMessageByID(ctx, store.DB(), ing1.Message.ID)
	if err != nil {
		t.Fatalf("get msg1 after tamper: %v", err)
	}
	if db.FormatTime(afterTamper1.DateUTC) != oldDateStr || afterTamper1.ParseWarning != oldWarn1 {
		t.Fatalf("tampered message row must NOT be updated: date=%s warn=%q",
			db.FormatTime(afterTamper1.DateUTC), afterTamper1.ParseWarning)
	}

	// Restore msg1 archive and verify path traversal archive_rel_path is also rejected fail-closed.
	if err := os.WriteFile(msg1Abs, origMsg1Bytes, 0o640); err != nil {
		t.Fatalf("restore msg1 archive: %v", err)
	}
	if _, err := store.DB().ExecContext(ctx,
		`UPDATE messages SET archive_rel_path = ? WHERE id = ?`,
		"archive/../../etc/passwd", ing1.Message.ID,
	); err != nil {
		t.Fatalf("set traversal archive_rel_path: %v", err)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"reparse-dates", "--data-dir", dataDir}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 on path traversal archive_rel_path, got %d", code)
	}
	if !strings.Contains(errOut.String(), "unsafe") && !strings.Contains(errOut.String(), "invalid") {
		t.Fatalf("expected path validation error in stderr, got %q", errOut.String())
	}
}

func TestCLIReindexFTSEndToEnd(t *testing.T) {
	t.Setenv("MAILHUB_DATA_DIR", "")
	ctx := context.Background()

	var out, errOut bytes.Buffer
	if code := run([]string{"reindex-fts"}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 without --data-dir, got %d (stderr=%s)", code, errOut.String())
	}

	dataDir := filepath.Join(t.TempDir(), "data")
	storageMgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer storageMgr.Close()

	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	engine := archive.NewEngine(store, storageMgr)
	acc := &db.Account{
		Name:             "Personal",
		Email:            "owner@example.org",
		ProviderType:     "generic",
		Sensitivity:      db.SensitivityPersonal,
		ArchiveTrigger:   db.ArchiveTriggerManual,
		RemoteRemoveMode: db.RemoteRemoveModeExpunge,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	rawHTMLBill := strings.Join([]string{
		"Message-ID: <html-bill-1@example.org>",
		"From: bank@example.org",
		"To: owner@example.org",
		"Subject: Statement Notice",
		"Date: Tue, 08 Dec 2026 08:00:00 +0000",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<html><head><style>.hidden{display:none}</style></head><body><script>var secret='NO_INDEX';</script>" +
			"<h2>招商银行信用卡账单</h2><p>本期应还金额 &yen;2,580.00，包含电子发票明细。</p></body></html>",
	}, "\r\n") + "\r\n"

	rawHTMLEmpty := strings.Join([]string{
		"Message-ID: <html-empty-2@example.org>",
		"From: tracker@example.org",
		"To: owner@example.org",
		"Subject: Pixel Only",
		"Date: Tue, 08 Dec 2026 09:00:00 +0000",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<html><head><style>body{margin:0}</style></head><body><img src=\"cid:pixel\"/></body></html>",
	}, "\r\n") + "\r\n"

	ingBill, err := engine.IngestLocal(ctx, archive.IngestRequest{AccountID: acc.ID, Raw: strings.NewReader(rawHTMLBill)})
	if err != nil {
		t.Fatalf("IngestLocal html bill: %v", err)
	}
	ingEmpty, err := engine.IngestLocal(ctx, archive.IngestRequest{AccountID: acc.ID, Raw: strings.NewReader(rawHTMLEmpty)})
	if err != nil {
		t.Fatalf("IngestLocal html empty: %v", err)
	}

	// Newly ingested HTML-only mail must already be searchable out of the box (LR-03).
	if found, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{Query: "招商银行信用卡账单"}); err != nil || len(found) != 1 {
		t.Fatalf("expected newly ingested HTML-only bill searchable via FTS5, got len=%d err=%v", len(found), err)
	}

	// Simulate pre-LR-03 historical DB row where text_body was empty while html_body was stored.
	if _, err := store.DB().ExecContext(ctx, `UPDATE messages SET text_body = '', text_body_derived = 0 WHERE id IN (?, ?)`, ingBill.Message.ID, ingEmpty.Message.ID); err != nil {
		t.Fatalf("clear text_body for legacy simulation: %v", err)
	}
	if found, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{Query: "招商银行信用卡账单"}); err != nil || len(found) != 0 {
		t.Fatalf("expected cleared legacy row not searchable before reindex-fts, got len=%d err=%v", len(found), err)
	}

	// 1) Dry-run reports candidates without mutating SQLite or leaking body text.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"reindex-fts", "--data-dir", dataDir, "--dry-run"}, &out, &errOut); code != 0 {
		t.Fatalf("reindex-fts --dry-run failed exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "[DRY-RUN]") ||
		!strings.Contains(out.String(), "candidates=2 updated=1 unchanged=1 fts_rebuilt=false failed=0") {
		t.Fatalf("unexpected dry-run summary: %q", out.String())
	}
	if strings.Contains(out.String(), "招商银行") || strings.Contains(out.String(), "2,580") {
		t.Fatalf("dry-run leaked message content: %q", out.String())
	}
	if afterDry, _ := db.GetMessageByID(ctx, store.DB(), ingBill.Message.ID); afterDry.TextBody != "" {
		t.Fatalf("dry-run mutated text_body: %q", afterDry.TextBody)
	}

	// 2) Live reindex-fts backfills text_body and rebuilds FTS5.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"reindex-fts", "--data-dir", dataDir}, &out, &errOut); code != 0 {
		t.Fatalf("reindex-fts live failed exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "[LIVE]") ||
		!strings.Contains(out.String(), "candidates=2 updated=1 unchanged=1 fts_rebuilt=true failed=0") {
		t.Fatalf("unexpected live summary: %q", out.String())
	}

	// Verify both FTS5 (>=3 chars) and LIKE (2 chars) match the backfilled HTML-only email,
	// text_body_derived=true is persisted, and <script> was NOT indexed.
	if afterLive, err := db.GetMessageByID(ctx, store.DB(), ingBill.Message.ID); err != nil || !afterLive.TextBodyDerived {
		t.Fatalf("expected text_body_derived=true after reindex-fts, got derived=%v err=%v", afterLive != nil && afterLive.TextBodyDerived, err)
	}
	if found, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{Query: "招商银行信用卡账单"}); err != nil || len(found) != 1 || found[0].ID != ingBill.Message.ID {
		t.Fatalf("expected FTS5 match after reindex-fts, got len=%d err=%v", len(found), err)
	}
	if found, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{Query: "账单"}); err != nil || len(found) != 1 || found[0].ID != ingBill.Message.ID {
		t.Fatalf("expected 2-char LIKE match after reindex-fts, got len=%d err=%v", len(found), err)
	}
	if found, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{Query: "NO_INDEX"}); err != nil || len(found) != 0 {
		t.Fatalf("script content must not be indexed, got len=%d err=%v", len(found), err)
	}

	// 3) Idempotent second run updates 0 rows (only empty-text HTML row remains unchanged).
	out.Reset()
	errOut.Reset()
	if code := run([]string{"reindex-fts", "--data-dir", dataDir}, &out, &errOut); code != 0 {
		t.Fatalf("idempotent reindex-fts failed exit=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "candidates=1 updated=0 unchanged=1 fts_rebuilt=true failed=0") {
		t.Fatalf("unexpected idempotent summary: %q", out.String())
	}

	// 4) Tampered archive .eml must fail closed without updating SQLite.
	if _, err := store.DB().ExecContext(ctx, `UPDATE messages SET text_body = '' WHERE id = ?`, ingBill.Message.ID); err != nil {
		t.Fatal(err)
	}
	billAbs := filepath.Join(dataDir, filepath.FromSlash(ingBill.Message.ArchiveRelPath))
	origBytes, err := os.ReadFile(billAbs)
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), origBytes...)
	tampered[len(tampered)-2] ^= 0x01
	if err := os.WriteFile(billAbs, tampered, 0o640); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"reindex-fts", "--data-dir", dataDir}, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 on tampered archive, got %d", code)
	}
	if !strings.Contains(errOut.String(), "digest mismatch") {
		t.Fatalf("expected digest mismatch error, got %q", errOut.String())
	}
	if afterTamper, _ := db.GetMessageByID(ctx, store.DB(), ingBill.Message.ID); afterTamper.TextBody != "" {
		t.Fatalf("tampered archive must not update text_body: %q", afterTamper.TextBody)
	}
}

func TestLoadServeOptionsWebhookAllowPrivateDefaultFalse(t *testing.T) {
	t.Setenv("MAILHUB_WEBHOOK_ALLOW_PRIVATE", "")
	if opts := loadServeOptionsFromEnv(); opts.WebhookAllowPrivate {
		t.Fatal("expected MAILHUB_WEBHOOK_ALLOW_PRIVATE default to be false")
	}

	t.Setenv("MAILHUB_WEBHOOK_ALLOW_PRIVATE", "true")
	if opts := loadServeOptionsFromEnv(); !opts.WebhookAllowPrivate {
		t.Fatal("expected MAILHUB_WEBHOOK_ALLOW_PRIVATE=true to enable private webhook targets")
	}

	t.Setenv("MAILHUB_WEBHOOK_ALLOW_PRIVATE", "1")
	if opts := loadServeOptionsFromEnv(); !opts.WebhookAllowPrivate {
		t.Fatal("expected MAILHUB_WEBHOOK_ALLOW_PRIVATE=1 to enable private webhook targets")
	}

	t.Setenv("MAILHUB_WEBHOOK_ALLOW_PRIVATE", "false")
	if opts := loadServeOptionsFromEnv(); opts.WebhookAllowPrivate {
		t.Fatal("expected MAILHUB_WEBHOOK_ALLOW_PRIVATE=false to disable private webhook targets")
	}
}

func copyFileBytes(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(dst), err)
	}
	if err := os.WriteFile(dst, b, 0o640); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func copyDirTree(t *testing.T, srcRoot, dstRoot string) {
	t.Helper()
	err := filepath.WalkDir(srcRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcRoot, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		copyFileBytes(t, p, target)
		return nil
	})
	if err != nil {
		t.Fatalf("copyDirTree %s -> %s: %v", srcRoot, dstRoot, err)
	}
}
