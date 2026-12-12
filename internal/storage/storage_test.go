package storage

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestAtomicCommitVerifyAndCategories(t *testing.T) {
	mgr, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	raw := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: Hello\r\n\r\nSynthetic body.\r\n")
	dt := time.Date(2026, 12, 8, 7, 15, 22, 0, time.UTC)

	cases := []struct {
		name     string
		account  string
		cat      ArchiveCategory
		wantPref string
	}{
		{name: "normal", account: "example.org", cat: CategoryNormal, wantPref: "archive/example.org/2026/2026-12/20261208T071522Z_"},
		{name: "sent", account: "WorkMail", cat: CategorySent, wantPref: "archive/WorkMail/Sent/2026/2026-12/20261208T071522Z_"},
		{name: "legacy", account: "Google", cat: CategoryLegacyTemp, wantPref: "archive/_legacy_temp/Google/2026/2026-12/20261208T071522Z_"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp, err := mgr.WriteTemp(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("WriteTemp: %v", err)
			}
			if tmp.Size != int64(len(raw)) {
				t.Fatalf("size mismatch: got %d, want %d", tmp.Size, len(raw))
			}

			relPath, err := mgr.CommitArchive(tmp.TmpPath, tc.account, tc.cat, dt, tmp.SHA256)
			if err != nil {
				t.Fatalf("CommitArchive: %v", err)
			}
			if !strings.HasPrefix(relPath, tc.wantPref) || !strings.HasSuffix(relPath, ".eml") {
				t.Fatalf("unexpected relPath %q (want prefix %q)", relPath, tc.wantPref)
			}

			// Temp file must be cleaned up after atomic link publish.
			if _, err := os.Stat(tmp.TmpPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected temp file removed after commit, got err=%v", err)
			}

			// VerifyArchive passes on untouched file.
			if err := mgr.VerifyArchive(relPath, tmp.SHA256, tmp.Size); err != nil {
				t.Fatalf("VerifyArchive valid: %v", err)
			}

			// Idempotent re-commit of identical content succeeds without overwriting.
			tmp2, err := mgr.WriteTemp(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("WriteTemp 2: %v", err)
			}
			relPath2, err := mgr.CommitArchive(tmp2.TmpPath, tc.account, tc.cat, dt, tmp2.SHA256)
			if err != nil || relPath2 != relPath {
				t.Fatalf("idempotent commit failed: relPath2=%q err=%v", relPath2, err)
			}
		})
	}
}

func TestVerifyArchiveDetectsMissingAndTampered(t *testing.T) {
	mgr, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	raw := []byte("Subject: Immutable\r\n\r\nOriginal bytes.\r\n")
	tmp, err := mgr.WriteTemp(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("WriteTemp: %v", err)
	}
	relPath, err := mgr.CommitArchive(tmp.TmpPath, "QQMail", CategoryNormal, time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC), tmp.SHA256)
	if err != nil {
		t.Fatalf("CommitArchive: %v", err)
	}

	absPath, err := mgr.ResolveArchivePath(relPath)
	if err != nil {
		t.Fatalf("ResolveArchivePath: %v", err)
	}

	// Same-length byte tampering must fail VerifyArchive.
	tampered := append([]byte(nil), raw...)
	tampered[len(tampered)-3] ^= 0xFF
	if err := os.WriteFile(absPath, tampered, 0o640); err != nil {
		t.Fatalf("tamper write: %v", err)
	}
	if err := mgr.VerifyArchive(relPath, tmp.SHA256, tmp.Size); !errors.Is(err, ErrArchiveCorrupted) {
		t.Fatalf("expected ErrArchiveCorrupted for tampered file, got %v", err)
	}

	// Size mismatch must fail VerifyArchive.
	if err := os.WriteFile(absPath, append(raw, '!'), 0o640); err != nil {
		t.Fatalf("size tamper write: %v", err)
	}
	if err := mgr.VerifyArchive(relPath, tmp.SHA256, tmp.Size); !errors.Is(err, ErrArchiveCorrupted) {
		t.Fatalf("expected ErrArchiveCorrupted for size mismatch, got %v", err)
	}

	// Missing file must fail VerifyArchive.
	if err := os.Remove(absPath); err != nil {
		t.Fatalf("remove archive: %v", err)
	}
	if err := mgr.VerifyArchive(relPath, tmp.SHA256, tmp.Size); !errors.Is(err, ErrArchiveMissing) {
		t.Fatalf("expected ErrArchiveMissing for missing file, got %v", err)
	}
}

func TestPathTraversalAndSymlinkEscapeBlocked(t *testing.T) {
	mgr, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	raw := []byte("Subject: Protected Archive Original\r\n\r\nMust never be deleted via symlink.\r\n")
	tmp, err := mgr.WriteTemp(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("WriteTemp: %v", err)
	}

	// Reject traversal account names.
	for _, badAcc := range []string{"", ".", "..", "../evil", "a/b", `a\b`} {
		if _, err := mgr.CommitArchive(tmp.TmpPath, badAcc, CategoryNormal, time.Now().UTC(), tmp.SHA256); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("expected ErrInvalidPath for account %q, got %v", badAcc, err)
		}
	}

	// Reject committing files outside tmp/.
	outside := filepath.Join(t.TempDir(), "outside.eml")
	if err := os.WriteFile(outside, []byte("x"), 0o640); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if _, err := mgr.CommitArchive(outside, "QQMail", CategoryNormal, time.Now().UTC(), tmp.SHA256); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected ErrInvalidPath for outside tmpPath, got %v", err)
	}

	// Reject traversal strings in VerifyArchive.
	for _, bad := range []string{"/etc/passwd", "../secret.eml", "archive/../../etc/passwd", "collections/a.eml", `archive\a.eml`} {
		if err := mgr.VerifyArchive(bad, tmp.SHA256, tmp.Size); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("VerifyArchive(%q) expected ErrInvalidPath, got %v", bad, err)
		}
	}

	// Commit legitimate archive original.
	relPath, err := mgr.CommitArchive(tmp.TmpPath, "QQMail", CategoryNormal, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), tmp.SHA256)
	if err != nil {
		t.Fatalf("CommitArchive valid: %v", err)
	}
	archAbs, err := mgr.ResolveArchivePath(relPath)
	if err != nil {
		t.Fatalf("ResolveArchivePath: %v", err)
	}

	// P0-1 Regression 1: Symlink directory inside collections/ pointing to archive/<Account>/2026/2026-06.
	escapeDir := filepath.Join(mgr.DataDir(), "collections", "escape-dir")
	if err := os.Symlink(filepath.Dir(archAbs), escapeDir); err != nil {
		t.Fatalf("create escape dir symlink: %v", err)
	}
	// RemoveCollectionLink through symlink dir MUST fail and NEVER touch archive original!
	if err := mgr.RemoveCollectionLink("collections/escape-dir/" + path.Base(relPath)); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("RemoveCollectionLink through symlink dir expected ErrInvalidPath, got %v", err)
	}
	// EnsureCollectionLink into symlink dir MUST also fail!
	if _, err := mgr.EnsureCollectionLink(relPath, "escape-dir", "linked.eml"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("EnsureCollectionLink through symlink dir expected ErrInvalidPath, got %v", err)
	}
	// Verify archive original is 100% untouched!
	if err := mgr.VerifyArchive(relPath, tmp.SHA256, tmp.Size); err != nil {
		t.Fatalf("archive original damaged after symlink attack: %v", err)
	}

	// P0-1 Regression 2: Direct file symlink inside collections/Collect/ pointing to archive original.
	collectDir := filepath.Join(mgr.DataDir(), "collections", "Collect")
	if err := os.MkdirAll(collectDir, 0o750); err != nil {
		t.Fatalf("mkdir Collect: %v", err)
	}
	fileSym := filepath.Join(collectDir, "sneaky.eml")
	if err := os.Symlink(archAbs, fileSym); err != nil {
		t.Fatalf("create file symlink: %v", err)
	}
	if err := mgr.RemoveCollectionLink("collections/Collect/sneaky.eml"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("RemoveCollectionLink on symlink leaf expected ErrInvalidPath, got %v", err)
	}
	if err := mgr.VerifyArchive(relPath, tmp.SHA256, tmp.Size); err != nil {
		t.Fatalf("archive original must stay intact: %v", err)
	}

	// P0-1 Regression 3: Symlink inside archive/ pointing outside (or to another file) MUST fail VerifyArchive!
	archSymDir := filepath.Join(mgr.DataDir(), "archive", "SymAccount")
	if err := os.Symlink(filepath.Dir(archAbs), archSymDir); err != nil {
		t.Fatalf("create archive dir symlink: %v", err)
	}
	if err := mgr.VerifyArchive("archive/SymAccount/"+path.Base(relPath), tmp.SHA256, tmp.Size); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("VerifyArchive through symlink dir expected ErrInvalidPath, got %v", err)
	}

	archLeafSym := filepath.Join(filepath.Dir(archAbs), "leaf-sym.eml")
	if err := os.Symlink(archAbs, archLeafSym); err != nil {
		t.Fatalf("create archive leaf symlink: %v", err)
	}
	if err := mgr.VerifyArchive(path.Join(path.Dir(relPath), "leaf-sym.eml"), tmp.SHA256, tmp.Size); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("VerifyArchive on symlink leaf expected ErrInvalidPath, got %v", err)
	}

	// RemoveCollectionLink must NEVER allow deleting an archive/ path!
	if err := mgr.RemoveCollectionLink(relPath); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("RemoveCollectionLink on archive path must fail with ErrInvalidPath, got %v", err)
	}
	if err := mgr.RemoveCollectionLink("collections/../../" + relPath); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("RemoveCollectionLink traversal must fail with ErrInvalidPath, got %v", err)
	}
}

func TestCommitArchiveShortHashCollisionAndConcurrentSafety(t *testing.T) {
	mgr, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	dt := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// P0-2 Regression 1: Deterministic non-overwriting disambiguation on 8-hex prefix collision.
	rawNew := []byte("Subject: Incoming Message\r\n\r\nBrand new payload.\r\n")
	tmpNew, err := mgr.WriteTemp(bytes.NewReader(rawNew))
	if err != nil {
		t.Fatalf("WriteTemp: %v", err)
	}

	// Pre-plant a DIFFERENT immutable file occupying the exact <ts>_<sha8>.eml filename.
	existingContent := []byte("Subject: Pre-existing Different Message\r\n\r\nMust NOT be overwritten!\r\n")
	collisionRel := fmt.Sprintf("archive/Google/2026/2026-12/20261208T120000Z_%s.eml", tmpNew.SHA256[:8])
	collisionAbs := filepath.Join(mgr.DataDir(), filepath.FromSlash(collisionRel))
	if err := os.MkdirAll(filepath.Dir(collisionAbs), 0o750); err != nil {
		t.Fatalf("mkdir collision dir: %v", err)
	}
	if err := os.WriteFile(collisionAbs, existingContent, 0o640); err != nil {
		t.Fatalf("write pre-existing file: %v", err)
	}

	gotRel, err := mgr.CommitArchive(tmpNew.TmpPath, "Google", CategoryNormal, dt, tmpNew.SHA256)
	if err != nil {
		t.Fatalf("CommitArchive on short-hash collision failed: %v", err)
	}
	wantFullRel := fmt.Sprintf("archive/Google/2026/2026-12/20261208T120000Z_%s.eml", tmpNew.SHA256)
	if gotRel != wantFullRel {
		t.Fatalf("expected deterministic full-SHA disambiguation %q, got %q", wantFullRel, gotRel)
	}
	// Pre-existing file MUST remain byte-for-byte untouched!
	gotExisting, err := os.ReadFile(collisionAbs)
	if err != nil || !bytes.Equal(gotExisting, existingContent) {
		t.Fatalf("CRITICAL: pre-existing archive file was overwritten! err=%v", err)
	}
	if err := mgr.VerifyArchive(gotRel, tmpNew.SHA256, tmpNew.Size); err != nil {
		t.Fatalf("VerifyArchive disambiguated file failed: %v", err)
	}

	// P0-2 Regression 2: Concurrent commits of identical AND distinct messages at identical timestamp.
	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	sharedBody := []byte("Subject: Concurrent Shared\r\n\r\nSame content committed concurrently.\r\n")

	for i := 0; i < workers; i++ {
		i := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			st, err := mgr.WriteTemp(bytes.NewReader(sharedBody))
			if err != nil {
				errs <- err
				return
			}
			rel, err := mgr.CommitArchive(st.TmpPath, "example.org", CategoryNormal, dt, st.SHA256)
			if err != nil {
				errs <- err
				return
			}
			if err := mgr.VerifyArchive(rel, st.SHA256, st.Size); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			uniqBody := []byte(fmt.Sprintf("Subject: Concurrent Unique #%d\r\n\r\nPayload %d.\r\n", i, i))
			st, err := mgr.WriteTemp(bytes.NewReader(uniqBody))
			if err != nil {
				errs <- err
				return
			}
			rel, err := mgr.CommitArchive(st.TmpPath, "example.org", CategoryNormal, dt, st.SHA256)
			if err != nil {
				errs <- err
				return
			}
			if err := mgr.VerifyArchive(rel, st.SHA256, st.Size); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent CommitArchive error: %v", err)
	}
}

func TestCollectionHardLinkIsolationAndConflictRejection(t *testing.T) {
	mgr, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	dt := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	raw := []byte("From: sender@example.com\r\nSubject: Shared Content\r\n\r\nIdentical body across accounts.\r\n")

	// P1-2 Regression 1: Two accounts with identical content & timestamp get isolated collection paths.
	tmpA, err := mgr.WriteTemp(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("WriteTemp A: %v", err)
	}
	archA, err := mgr.CommitArchive(tmpA.TmpPath, "School", CategoryNormal, dt, tmpA.SHA256)
	if err != nil {
		t.Fatalf("CommitArchive A: %v", err)
	}
	tmpB, err := mgr.WriteTemp(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("WriteTemp B: %v", err)
	}
	archB, err := mgr.CommitArchive(tmpB.TmpPath, "QQMail", CategoryNormal, dt, tmpB.SHA256)
	if err != nil {
		t.Fatalf("CommitArchive B: %v", err)
	}

	linkNameA := CollectionLinkFilename("School", "msg_school_1", archA)
	linkNameB := CollectionLinkFilename("QQMail", "msg_qq_1", archB)
	if linkNameA == linkNameB {
		t.Fatalf("expected isolated collection filenames, both got %q", linkNameA)
	}

	colA, err := mgr.EnsureCollectionLink(archA, "Collect", linkNameA)
	if err != nil {
		t.Fatalf("EnsureCollectionLink A: %v", err)
	}
	colB, err := mgr.EnsureCollectionLink(archB, "Collect", linkNameB)
	if err != nil {
		t.Fatalf("EnsureCollectionLink B: %v", err)
	}

	// Removing A's collection link must NOT affect B's collection link or either archive original!
	if err := mgr.RemoveCollectionLink(colA); err != nil {
		t.Fatalf("RemoveCollectionLink A: %v", err)
	}
	colBAbs, _ := mgr.ResolveCollectionPath(colB)
	if _, err := os.Stat(colBAbs); err != nil {
		t.Fatalf("B's collection link must remain intact after removing A: %v", err)
	}
	if err := mgr.VerifyArchive(archA, tmpA.SHA256, tmpA.Size); err != nil {
		t.Fatalf("archive A damaged after RemoveCollectionLink: %v", err)
	}

	// P1-2 Regression 2: Existing collection file with SAME SIZE but DIFFERENT CONTENT must be strictly rejected!
	conflictName := "same_size_conflict.eml"
	conflictBytes := append([]byte(nil), raw...)
	conflictBytes[len(conflictBytes)-3] ^= 0xFF // exact same byte length, different SHA-256!
	conflictAbs := filepath.Join(mgr.DataDir(), "collections", "Collect", conflictName)
	if err := os.WriteFile(conflictAbs, conflictBytes, 0o640); err != nil {
		t.Fatalf("plant conflict file: %v", err)
	}
	if _, err := mgr.EnsureCollectionLink(archB, "Collect", conflictName); !errors.Is(err, ErrCollectionConflict) {
		t.Fatalf("expected ErrCollectionConflict for same-size different-content collision, got %v", err)
	}

	// Simulated EXDEV cross-device fallback copy with full SHA-256 verification.
	mgr.linkFn = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EXDEV}
	}
	colEXDEV, err := mgr.EnsureCollectionLink(archB, "School 分类/学术论文", "exdev_copied.eml")
	if err != nil {
		t.Fatalf("EnsureCollectionLink EXDEV fallback: %v", err)
	}
	colEXDEVAbs, _ := mgr.ResolveCollectionPath(colEXDEV)
	gotBytes, err := os.ReadFile(colEXDEVAbs)
	if err != nil || !bytes.Equal(gotBytes, raw) {
		t.Fatalf("fallback copy content mismatch: err=%v", err)
	}
	if err := mgr.RemoveCollectionLink(colEXDEV); err != nil {
		t.Fatalf("RemoveCollectionLink EXDEV: %v", err)
	}
	if err := mgr.VerifyArchive(archB, tmpB.SHA256, tmpB.Size); err != nil {
		t.Fatalf("archive B damaged after EXDEV removal: %v", err)
	}
}

func TestReadOnlyInspectorOpenVerifiedArchive(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewManager(dir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	raw := []byte("Date: 20 Oct 2025 19:13:08\r\nSubject: Verified Open Test\r\n\r\nSynthetic payload.\r\n")
	tmp, err := mgr.WriteTemp(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("WriteTemp: %v", err)
	}
	rel, err := mgr.CommitArchive(tmp.TmpPath, "TestAcc", CategoryNormal, time.Date(2025, 10, 20, 19, 13, 8, 0, time.UTC), tmp.SHA256)
	if err != nil {
		t.Fatalf("CommitArchive: %v", err)
	}

	inspector, err := NewReadOnlyInspector(dir)
	if err != nil {
		t.Fatalf("NewReadOnlyInspector: %v", err)
	}
	defer inspector.Close()

	// Valid archive opens rewound to offset 0 with exact content.
	f, err := inspector.OpenVerifiedArchive(rel, tmp.SHA256, tmp.Size)
	if err != nil {
		t.Fatalf("OpenVerifiedArchive valid: %v", err)
	}
	streamed, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		t.Fatalf("read verified file: %v", err)
	}
	if !bytes.Equal(streamed, raw) {
		t.Fatalf("OpenVerifiedArchive returned wrong bytes: got %q, want %q", string(streamed), string(raw))
	}

	// Wrong digest must fail closed with ErrArchiveCorrupted.
	badSHA := strings.Repeat("0", 64)
	if badSHA == tmp.SHA256 {
		badSHA = strings.Repeat("1", 64)
	}
	if f2, err := inspector.OpenVerifiedArchive(rel, badSHA, tmp.Size); !errors.Is(err, ErrArchiveCorrupted) {
		if f2 != nil {
			_ = f2.Close()
		}
		t.Fatalf("expected ErrArchiveCorrupted on digest mismatch, got %v", err)
	}

	// Path traversal must fail closed with ErrInvalidPath.
	if f3, err := inspector.OpenVerifiedArchive("archive/../../etc/passwd", tmp.SHA256, tmp.Size); !errors.Is(err, ErrInvalidPath) {
		if f3 != nil {
			_ = f3.Close()
		}
		t.Fatalf("expected ErrInvalidPath on traversal, got %v", err)
	}
}
