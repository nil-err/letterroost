package storage

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDraftAttachmentsConfinementLimitAndCleanup(t *testing.T) {
	dataDir := t.TempDir()
	mgr, err := NewManager(dataDir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	// 1) Write and read back valid draft attachment.
	payload := []byte("synthetic attachment bytes 1234567890")
	rel, size, err := mgr.WriteDraftAttachment("drf_001", "datt_001", "invoice 2026.pdf", bytes.NewReader(payload), 1024)
	if err != nil {
		t.Fatalf("WriteDraftAttachment: %v", err)
	}
	if size != int64(len(payload)) {
		t.Fatalf("expected size=%d, got %d", len(payload), size)
	}
	if !strings.HasPrefix(rel, "drafts/drf_001/datt_001_") {
		t.Fatalf("unexpected draft attachment rel path: %q", rel)
	}

	f, err := mgr.OpenDraftAttachment(rel)
	if err != nil {
		t.Fatalf("OpenDraftAttachment: %v", err)
	}
	got, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("read back mismatch: got=%q err=%v", string(got), err)
	}

	// 2) Exceeding maxBytes must fail with ErrAttachmentTooLarge and clean up partial file.
	if _, _, err := mgr.WriteDraftAttachment("drf_001", "datt_big", "huge.bin", bytes.NewReader(bytes.Repeat([]byte("A"), 200)), 100); !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("expected ErrAttachmentTooLarge, got %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(dataDir, "drafts", "drf_001"))
	if len(entries) != 1 {
		t.Fatalf("expected partial oversized file removed, found %d entries", len(entries))
	}

	// 3) Traversal, CRLF filename, and non-drafts prefix must be strictly rejected.
	if _, _, err := mgr.WriteDraftAttachment("../escape", "datt_x", "a.txt", strings.NewReader("x"), 1024); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected ErrInvalidPath for draftID traversal, got %v", err)
	}
	if _, _, err := mgr.WriteDraftAttachment("drf_001", "datt_crlf", "bad\r\nname.txt", strings.NewReader("x"), 1024); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected ErrInvalidPath for CRLF filename, got %v", err)
	}
	if _, err := mgr.OpenDraftAttachment("archive/WorkMail/2026/a.eml"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected ErrInvalidPath opening archive/ via OpenDraftAttachment, got %v", err)
	}
	if err := mgr.RemoveDraftAttachment("archive/WorkMail/2026/a.eml"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected ErrInvalidPath removing archive/ via RemoveDraftAttachment, got %v", err)
	}

	// 4) RemoveDraftAttachment deletes single file; RemoveDraftDir deletes directory cleanly.
	if err := mgr.RemoveDraftAttachment(rel); err != nil {
		t.Fatalf("RemoveDraftAttachment: %v", err)
	}
	if _, err := mgr.OpenDraftAttachment(rel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist after removal, got %v", err)
	}

	if _, _, err := mgr.WriteDraftAttachment("drf_001", "datt_002", "b.txt", strings.NewReader("hi"), 1024); err != nil {
		t.Fatalf("WriteDraftAttachment 2: %v", err)
	}
	if err := mgr.RemoveDraftDir("drf_001"); err != nil {
		t.Fatalf("RemoveDraftDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "drafts", "drf_001")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected draft dir deleted, got err=%v", err)
	}
}
