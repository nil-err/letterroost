package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func seedBackupTestStore(t *testing.T, dataDir string) (*Store, *Account) {
	t.Helper()
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("Open live store: %v", err)
	}
	acc := &Account{
		Name:             "QQMail",
		Email:            "owner@qq.test",
		ProviderType:     "qqmail",
		Sensitivity:      SensitivityPersonal,
		ArchiveTrigger:   ArchiveTriggerManual,
		RemoteRemoveMode: RemoteRemoveModeExpunge,
	}
	if err := CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	for i := 0; i < 5; i++ {
		raw := fmt.Sprintf("seed-message-%d", i)
		sum := sha256.Sum256([]byte(raw))
		m := &Message{
			AccountID:      acc.ID,
			Subject:        fmt.Sprintf("Seed Message %d", i),
			TextBody:       "Synthetic backup seed body",
			DateUTC:        time.Date(2026, 12, 8, 8, i, 0, 0, time.UTC),
			ReceivedAt:     time.Date(2026, 12, 8, 8, i, 0, 0, time.UTC),
			ArchiveRelPath: fmt.Sprintf("archive/QQMail/2026/2026-12/seed_%d.eml", i),
			ContentSHA256:  hex.EncodeToString(sum[:]),
			RawSize:        int64(len(raw)),
			State:          StateArchivedLocal,
			InboxActive:    true,
		}
		if err := InsertMessage(ctx, store.DB(), m); err != nil {
			t.Fatalf("InsertMessage seed %d: %v", i, err)
		}
	}
	return store, acc
}

func TestBackupDatabaseOnlineConcurrentWritesAndRotation(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, acc := seedBackupTestStore(t, dataDir)
	defer store.Close()

	// Start active concurrent writer goroutine continuously writing to the live WAL DB.
	stopWrite := make(chan struct{})
	var written atomic.Int64
	var writeErr atomic.Value
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stopWrite:
				return
			default:
			}
			raw := fmt.Sprintf("concurrent-write-%d", i)
			sum := sha256.Sum256([]byte(raw))
			msg := &Message{
				AccountID:      acc.ID,
				Subject:        fmt.Sprintf("Concurrent Message %d", i),
				TextBody:       "Active WAL write while VACUUM INTO runs",
				DateUTC:        time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second),
				ReceivedAt:     time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC),
				ArchiveRelPath: fmt.Sprintf("archive/QQMail/2026/2026-12/conc_%d.eml", i),
				ContentSHA256:  hex.EncodeToString(sum[:]),
				RawSize:        int64(len(raw)),
				State:          StateArchivedLocal,
				InboxActive:    true,
			}
			if err := InsertMessage(ctx, store.DB(), msg); err != nil {
				writeErr.Store(err)
				return
			}
			written.Add(1)
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Wait until concurrent writes are actively flowing.
	deadline := time.Now().Add(3 * time.Second)
	for written.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Place an unrelated regular file inside db/snapshots/ that MUST NOT be pruned.
	snapshotsDir := filepath.Join(dataDir, "db", "snapshots")
	if err := os.MkdirAll(snapshotsDir, 0o750); err != nil {
		t.Fatalf("mkdir snapshots: %v", err)
	}
	unrelatedPath := filepath.Join(snapshotsDir, "notes-keep.txt")
	if err := os.WriteFile(unrelatedPath, []byte("do not delete"), 0o600); err != nil {
		t.Fatalf("write unrelated file: %v", err)
	}

	// Take 5 managed snapshots while concurrent writes proceed (including two in the exact same second).
	baseTime := time.Date(2026, 12, 8, 4, 30, 0, 0, time.UTC)
	times := []time.Time{
		baseTime,
		baseTime, // same second collision test -> _01.sqlite
		baseTime.Add(1 * time.Minute),
		baseTime.Add(2 * time.Minute),
		baseTime.Add(3 * time.Minute),
	}

	var results []*BackupResult
	for idx, ts := range times {
		tsCopy := ts
		res, err := BackupDatabase(ctx, BackupOptions{
			DataDir: dataDir,
			Keep:    3,
			Now:     func() time.Time { return tsCopy },
		})
		if err != nil {
			close(stopWrite)
			wg.Wait()
			t.Fatalf("BackupDatabase #%d failed under concurrent writes: %v", idx, err)
		}
		results = append(results, res)

		// Verify snapshot permissions, standalone integrity, and baseline row presence.
		fi, err := os.Stat(res.SnapshotPath)
		if err != nil {
			t.Fatalf("stat snapshot #%d: %v", idx, err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("expected snapshot mode 0600, got %o", fi.Mode().Perm())
		}
		if err := VerifySnapshotReadOnly(ctx, res.SnapshotPath); err != nil {
			t.Fatalf("VerifySnapshotReadOnly #%d: %v", idx, err)
		}

		snapStore, err := OpenReadOnly(ctx, res.SnapshotPath)
		if err != nil {
			t.Fatalf("OpenReadOnly snapshot #%d: %v", idx, err)
		}
		var count int
		if err := snapStore.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&count); err != nil {
			_ = snapStore.Close()
			t.Fatalf("count messages in snapshot #%d: %v", idx, err)
		}
		_ = snapStore.Close()
		if count < 5 {
			t.Fatalf("snapshot #%d missing seeded rows: count=%d", idx, count)
		}
	}

	close(stopWrite)
	wg.Wait()
	if v := writeErr.Load(); v != nil {
		t.Fatalf("concurrent writer encountered error: %v", v)
	}

	// Verify same-second disambiguator produced distinct file name.
	if results[0].SnapshotPath == results[1].SnapshotPath {
		t.Fatalf("same-second backups collided on identical path %q", results[0].SnapshotPath)
	}
	if !strings.HasSuffix(results[1].SnapshotPath, "20261208T043000Z_01.sqlite") {
		t.Fatalf("expected _01 disambiguator, got %q", results[1].SnapshotPath)
	}

	// Verify rotation kept exactly the latest 3 managed snapshots and preserved unrelated file.
	if len(results[3].PrunedPaths) != 1 || len(results[4].PrunedPaths) != 1 {
		t.Fatalf("expected 1 pruned on #4 and #5, got #4=%v #5=%v", results[3].PrunedPaths, results[4].PrunedPaths)
	}
	for _, oldPath := range []string{results[0].SnapshotPath, results[1].SnapshotPath} {
		if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected pruned snapshot %q to be removed, stat err=%v", oldPath, err)
		}
	}
	for _, keptPath := range []string{results[2].SnapshotPath, results[3].SnapshotPath, results[4].SnapshotPath} {
		if _, err := os.Stat(keptPath); err != nil {
			t.Fatalf("expected retained snapshot %q to exist: %v", keptPath, err)
		}
	}
	if _, err := os.Stat(unrelatedPath); err != nil {
		t.Fatalf("unrelated file must never be pruned: %v", err)
	}
}

func TestBackupDatabaseOutputPathSecurityGuards(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, _ := seedBackupTestStore(t, dataDir)
	defer store.Close()

	// Create archive dir and a symlink inside temp dir to test symlink guards.
	archiveDir := filepath.Join(dataDir, "archive")
	if err := os.MkdirAll(archiveDir, 0o750); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	outsideDir := t.TempDir()
	symlinkFile := filepath.Join(outsideDir, "link.sqlite")
	if err := os.Symlink(filepath.Join(outsideDir, "target.sqlite"), symlinkFile); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	symlinkToArchive := filepath.Join(outsideDir, "archive-link")
	if err := os.Symlink(archiveDir, symlinkToArchive); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	unsafeOutputs := []string{
		"../escape.sqlite",
		"sub/../../escape.sqlite",
		filepath.Join(outsideDir, "dir") + "/../escape.sqlite",
		filepath.Join(dataDir, "db", "mailhub.sqlite"),
		filepath.Join(dataDir, "db", "mailhub.sqlite-wal"),
		filepath.Join(dataDir, "db", "mailhub.sqlite-shm"),
		filepath.Join(dataDir, "archive", "evil.sqlite"),
		filepath.Join(dataDir, "collections", "evil.sqlite"),
		filepath.Join(dataDir, "drafts", "evil.sqlite"),
		filepath.Join(dataDir, "tmp", "evil.sqlite"),
		symlinkFile,
		filepath.Join(symlinkToArchive, "sneaky.sqlite"),
		outsideDir,
		outsideDir + "/",
	}

	for _, outPath := range unsafeOutputs {
		_, err := BackupDatabase(ctx, BackupOptions{
			DataDir:    dataDir,
			OutputPath: outPath,
		})
		if !errors.Is(err, ErrUnsafeBackupPath) {
			t.Errorf("expected ErrUnsafeBackupPath for %q, got %v", outPath, err)
		}
	}

	// Create 2 managed snapshots first, then create an explicit --output snapshot and verify managed ones aren't pruned.
	t1 := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	if _, err := BackupDatabase(ctx, BackupOptions{DataDir: dataDir, Keep: 3, Now: func() time.Time { return t1 }}); err != nil {
		t.Fatalf("managed backup 1: %v", err)
	}
	if _, err := BackupDatabase(ctx, BackupOptions{DataDir: dataDir, Keep: 3, Now: func() time.Time { return t1.Add(time.Minute) }}); err != nil {
		t.Fatalf("managed backup 2: %v", err)
	}

	customOut := filepath.Join(outsideDir, "nested", "pre-upgrade.sqlite")
	res, err := BackupDatabase(ctx, BackupOptions{
		DataDir:    dataDir,
		OutputPath: customOut,
		Keep:       1, // Must NOT prune managed snapshots when explicit OutputPath is set.
	})
	if err != nil {
		t.Fatalf("custom output backup failed: %v", err)
	}
	if res.SnapshotPath != customOut || len(res.PrunedPaths) != 0 {
		t.Fatalf("unexpected custom backup result: %+v", res)
	}
	if err := VerifySnapshotReadOnly(ctx, customOut); err != nil {
		t.Fatalf("verify custom snapshot: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(dataDir, "db", "snapshots"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected 2 managed snapshots preserved, got len=%d err=%v", len(entries), err)
	}
}

func TestVerifySnapshotReadOnlyRejectsCorruptAndWALFiles(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, _ := seedBackupTestStore(t, dataDir)

	// 1) A live WAL-mode database must be rejected by VerifySnapshotReadOnly.
	livePath := filepath.Join(dataDir, "db", "mailhub.sqlite")
	if err := VerifySnapshotReadOnly(ctx, livePath); err == nil {
		t.Fatal("expected VerifySnapshotReadOnly to reject live WAL database")
	}

	// 2) Create a valid snapshot, then corrupt its pages and verify integrity_check catches it.
	res, err := BackupDatabase(ctx, BackupOptions{DataDir: dataDir})
	if err != nil {
		t.Fatalf("BackupDatabase: %v", err)
	}
	_ = store.Close()

	raw, err := os.ReadFile(res.SnapshotPath)
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if len(raw) < 8192 {
		t.Fatalf("unexpectedly tiny snapshot: %d bytes", len(raw))
	}
	// Corrupt page 2's B-tree page header (offset 4096) so SQLite PRAGMA integrity_check detects corruption.
	corruptPath := filepath.Join(t.TempDir(), "corrupt.sqlite")
	corrupt := append([]byte(nil), raw...)
	for i := 4096; i < 4128 && i < len(corrupt); i++ {
		corrupt[i] ^= 0xFF
	}
	if err := os.WriteFile(corruptPath, corrupt, 0o600); err != nil {
		t.Fatalf("write corrupt snapshot: %v", err)
	}
	if err := VerifySnapshotReadOnly(ctx, corruptPath); err == nil {
		t.Fatal("expected VerifySnapshotReadOnly to fail on corrupted SQLite file")
	}
}

func TestJournalSizeLimitAndCheckpointTruncate(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, acc := seedBackupTestStore(t, dataDir)
	defer store.Close()

	var limit int64
	if err := store.DB().QueryRowContext(ctx, `PRAGMA journal_size_limit`).Scan(&limit); err != nil {
		t.Fatalf("read journal_size_limit: %v", err)
	}
	if limit != DefaultJournalSizeLimitBytes {
		t.Fatalf("journal_size_limit = %d, want %d", limit, DefaultJournalSizeLimitBytes)
	}

	// Write enough payload to grow -wal visibly before checkpointing.
	payload := strings.Repeat("WAL-GROWTH-PAYLOAD-", 1024)
	for i := 0; i < 20; i++ {
		raw := fmt.Sprintf("wal-msg-%d-%s", i, payload)
		sum := sha256.Sum256([]byte(raw))
		if err := InsertMessage(ctx, store.DB(), &Message{
			AccountID:      acc.ID,
			Subject:        fmt.Sprintf("WAL Msg %d", i),
			TextBody:       payload,
			DateUTC:        time.Date(2026, 12, 25, 1, i, 0, 0, time.UTC),
			ReceivedAt:     time.Date(2026, 12, 25, 1, i, 0, 0, time.UTC),
			ArchiveRelPath: fmt.Sprintf("archive/QQMail/2026/2026-12/wal_%d.eml", i),
			ContentSHA256:  hex.EncodeToString(sum[:]),
			RawSize:        int64(len(raw)),
			State:          StateArchivedLocal,
			InboxActive:    true,
		}); err != nil {
			t.Fatalf("InsertMessage wal %d: %v", i, err)
		}
	}

	walPath := filepath.Join(dataDir, "db", "mailhub.sqlite-wal")
	fiBefore, err := os.Stat(walPath)
	if err != nil {
		t.Fatalf("stat wal before checkpoint: %v", err)
	}
	if fiBefore.Size() == 0 {
		t.Fatalf("expected non-empty -wal before checkpoint")
	}

	res, err := store.CheckpointTruncate(ctx)
	if err != nil {
		t.Fatalf("CheckpointTruncate: %v", err)
	}
	if res.Busy != 0 {
		t.Fatalf("expected non-busy checkpoint, got %+v", res)
	}

	fiAfter, err := os.Stat(walPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat wal after checkpoint: %v", err)
	}
	if err == nil && fiAfter.Size() != 0 {
		t.Fatalf("expected -wal truncated to 0 bytes, got %d", fiAfter.Size())
	}
}

func TestBackupDatabaseExternalOutputDirAndKeepOne(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, _ := seedBackupTestStore(t, dataDir)
	defer store.Close()

	externalDir := filepath.Join(t.TempDir(), "off-hot-disk", "snapshots")
	t0 := time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC)

	var lastSnap string
	for i := 0; i < 3; i++ {
		ts := t0.Add(time.Duration(i) * time.Minute)
		res, err := BackupDatabase(ctx, BackupOptions{
			DataDir:   dataDir,
			OutputDir: externalDir,
			Keep:      1,
			Now:       func() time.Time { return ts },
		})
		if err != nil {
			t.Fatalf("BackupDatabase external #%d: %v", i, err)
		}
		if filepath.Dir(res.SnapshotPath) != externalDir {
			t.Fatalf("expected snapshot in %q, got %q", externalDir, res.SnapshotPath)
		}
		if err := VerifySnapshotReadOnly(ctx, res.SnapshotPath); err != nil {
			t.Fatalf("VerifySnapshotReadOnly #%d: %v", i, err)
		}
		lastSnap = res.SnapshotPath
	}

	entries, err := os.ReadDir(externalDir)
	if err != nil {
		t.Fatalf("ReadDir externalDir: %v", err)
	}
	if len(entries) != 1 || filepath.Join(externalDir, entries[0].Name()) != lastSnap {
		t.Fatalf("expected exactly 1 retained snapshot (%q), got %d entries", lastSnap, len(entries))
	}
	if _, err := os.Stat(filepath.Join(dataDir, "db", "snapshots")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected default db/snapshots not created when OutputDir is set, stat err=%v", err)
	}

	// Post-backup WAL checkpoint should have truncated -wal to 0 bytes.
	walPath := filepath.Join(dataDir, "db", "mailhub.sqlite-wal")
	if fi, err := os.Stat(walPath); err == nil && fi.Size() != 0 {
		t.Fatalf("expected post-backup WAL truncated to 0 bytes, got %d", fi.Size())
	}

	// Reject unsafe OutputDir values and mutually exclusive OutputPath+OutputDir.
	symlinkDir := filepath.Join(t.TempDir(), "sym-out")
	if err := os.Symlink(externalDir, symlinkDir); err != nil {
		t.Fatal(err)
	}
	for _, badDir := range []string{
		"../escape-dir",
		dataDir,
		filepath.Join(dataDir, "db"),
		filepath.Join(dataDir, "archive"),
		symlinkDir,
	} {
		if _, err := BackupDatabase(ctx, BackupOptions{DataDir: dataDir, OutputDir: badDir, Keep: 1}); !errors.Is(err, ErrUnsafeBackupPath) {
			t.Errorf("expected ErrUnsafeBackupPath for OutputDir=%q, got %v", badDir, err)
		}
	}
	if _, err := BackupDatabase(ctx, BackupOptions{
		DataDir:    dataDir,
		OutputPath: filepath.Join(t.TempDir(), "one.sqlite"),
		OutputDir:  externalDir,
	}); !errors.Is(err, ErrUnsafeBackupPath) {
		t.Fatalf("expected ErrUnsafeBackupPath when both OutputPath and OutputDir are set, got %v", err)
	}
}
