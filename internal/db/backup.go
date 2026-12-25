package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultSnapshotKeep is the default number of managed snapshots retained in <dataDir>/db/snapshots/.
	DefaultSnapshotKeep = 3
)

var (
	// ErrUnsafeBackupPath indicates a rejected output path (traversal, symlink, or protected path).
	ErrUnsafeBackupPath = errors.New("unsafe backup output path")

	ErrBackupOutputExists = errors.New("backup output already exists")
	// ErrIntegrityCheckFailed indicates PRAGMA integrity_check did not return "ok".
	ErrIntegrityCheckFailed = errors.New("sqlite integrity check failed")

	managedSnapshotPattern = regexp.MustCompile(`^mailhub-\d{8}T\d{6}Z(?:_\d{2,})?\.sqlite$`)
)

// BackupOptions configures an online atomic SQLite VACUUM INTO snapshot.
type BackupOptions struct {
	Overwrite  bool
	DataDir    string
	OutputPath string
	OutputDir  string
	Keep       int
	Now        func() time.Time
}

// BackupResult summarizes a verified SQLite snapshot operation.
type BackupResult struct {
	SnapshotPath string
	SizeBytes    int64
	PrunedPaths  []string
}

// CollectionRebuildItem joins a folder_items row with its folder path, archive original, and account name.
type CollectionRebuildItem struct {
	FolderID          string
	FolderPath        string
	MessageID         string
	AccountName       string
	ArchiveRelPath    string
	ContentSHA256     string
	RawSize           int64
	CollectionRelPath string
}

// ArchiveVerifyItem holds the integrity metadata for an archived message original.
type ArchiveVerifyItem struct {
	MessageID      string
	ArchiveRelPath string
	ContentSHA256  string
	RawSize        int64
}

// CheckIntegrity runs SQLite PRAGMA integrity_check and requires a single "ok" result row.
func CheckIntegrity(ctx context.Context, q DBTX) error {
	rows, err := q.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return fmt.Errorf("%w: query failed: %v", ErrIntegrityCheckFailed, err)
	}
	defer rows.Close()

	var results []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return fmt.Errorf("%w: scan failed: %v", ErrIntegrityCheckFailed, err)
		}
		results = append(results, line)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%w: iterate failed: %v", ErrIntegrityCheckFailed, err)
	}
	if len(results) != 1 || results[0] != "ok" {
		return fmt.Errorf("%w: %s", ErrIntegrityCheckFailed, strings.Join(results, "; "))
	}
	return nil
}

// VerifySnapshotReadOnly opens a snapshot strictly read-only, validates the LetterRoost schema,
// confirms zero WAL dependency (non-WAL journal mode and no -wal/-shm sidecars), and runs
// PRAGMA integrity_check.
func VerifySnapshotReadOnly(ctx context.Context, snapshotPath string) error {
	absPath, err := filepath.Abs(snapshotPath)
	if err != nil {
		return fmt.Errorf("resolve snapshot path: %w", err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(absPath + suffix); err == nil {
			return fmt.Errorf("%w: unexpected sidecar %s exists", ErrIntegrityCheckFailed, filepath.Base(absPath+suffix))
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat snapshot sidecar %s: %w", suffix, err)
		}
	}

	store, err := OpenReadOnly(ctx, absPath)
	if err != nil {
		return fmt.Errorf("open snapshot read-only: %w", err)
	}
	defer store.Close()

	var journalMode string
	if err := store.DB().QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		return fmt.Errorf("inspect snapshot journal_mode: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(journalMode), "wal") {
		return fmt.Errorf("%w: snapshot must not require WAL mode (got %q)", ErrIntegrityCheckFailed, journalMode)
	}

	if err := CheckIntegrity(ctx, store.DB()); err != nil {
		return err
	}
	return nil
}

// BackupDatabase performs an online transactionally consistent SQLite snapshot using VACUUM INTO:
//  1. Validates source DB and output path (strictly rejecting path traversal, symlinks, and live/protected paths).
//  2. Runs VACUUM INTO a sibling temporary file inside the target directory.
//  3. Sets 0600 permissions and fsyncs the temporary snapshot file.
//  4. Verifies the temporary snapshot strictly read-only (schema + non-WAL + PRAGMA integrity_check == "ok").
//  5. Atomically publishes the verified snapshot to its final path and fsyncs the parent directory.
//  6. When writing to the managed <dataDir>/db/snapshots/ directory, prunes older managed snapshots beyond Keep.
func BackupDatabase(ctx context.Context, opts BackupOptions) (*BackupResult, error) {
	if strings.TrimSpace(opts.DataDir) == "" || strings.ContainsRune(opts.DataDir, 0) {
		return nil, fmt.Errorf("%w: data-dir must not be empty", ErrUnsafeBackupPath)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	absDataDir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data-dir: %w", err)
	}

	srcDBPath, err := verifySourceDB(absDataDir)
	if err != nil {
		return nil, err
	}

	hasOutputPath := strings.TrimSpace(opts.OutputPath) != ""
	hasOutputDir := strings.TrimSpace(opts.OutputDir) != ""
	if hasOutputPath && hasOutputDir {
		return nil, fmt.Errorf("%w: cannot specify both output path and output directory", ErrUnsafeBackupPath)
	}

	managed := !hasOutputPath
	keep := opts.Keep
	if managed {
		if keep <= 0 {
			keep = DefaultSnapshotKeep
		}
	}

	var finalPath, targetDir string
	if managed {
		var snapshotsDir string
		if hasOutputDir {
			snapshotsDir, err = resolveSafeOutputDir(absDataDir, srcDBPath, opts.OutputDir)
			if err != nil {
				return nil, err
			}
		} else {
			snapshotsDir, err = ensureSnapshotsDir(absDataDir)
			if err != nil {
				return nil, err
			}
		}
		targetDir = snapshotsDir
		finalPath, err = nextManagedSnapshotPath(snapshotsDir, nowFn().UTC())
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		finalPath, err = resolveSafeOutputPath(absDataDir, srcDBPath, opts.OutputPath)
		if err != nil {
			return nil, err
		}
		targetDir = filepath.Dir(finalPath)
		if err := os.MkdirAll(targetDir, 0o750); err != nil {
			return nil, fmt.Errorf("create output parent dir: %w", err)
		}
		// Re-check resolved parent after creation to guarantee no symlink escape into protected dirs.
		if err := verifyResolvedTargetNotProtected(absDataDir, srcDBPath, finalPath); err != nil {
			return nil, err
		}
	}

	overwrite := !managed && opts.Overwrite
	if err := checkBackupDestination(finalPath, overwrite); err != nil {
		return nil, err
	}

	tmpPath := filepath.Join(targetDir, fmt.Sprintf(".mailhub-backup-%s.sqlite.tmp", uuid.NewString()))
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
			_ = os.Remove(tmpPath + "-wal")
			_ = os.Remove(tmpPath + "-shm")
			_ = os.Remove(tmpPath + "-journal")
		}
	}()

	if err := vacuumIntoTemp(ctx, srcDBPath, tmpPath); err != nil {
		return nil, err
	}

	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return nil, fmt.Errorf("chmod snapshot temp file: %w", err)
	}
	sizeBytes, err := syncFileAndSize(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("fsync snapshot temp file: %w", err)
	}
	if sizeBytes <= 0 {
		return nil, fmt.Errorf("%w: empty snapshot produced", ErrIntegrityCheckFailed)
	}

	if err := VerifySnapshotReadOnly(ctx, tmpPath); err != nil {
		return nil, fmt.Errorf("verify snapshot before publish: %w", err)
	}

	if overwrite {
		if err := checkBackupDestination(finalPath, true); err != nil {
			return nil, err
		}
		if err := os.Rename(tmpPath, finalPath); err != nil {
			return nil, fmt.Errorf("atomic rename snapshot to %q: %w", finalPath, err)
		}
	} else {
		// A hard link publishes the complete file atomically and fails if another
		// backup or process created the destination after the initial check.
		if err := os.Link(tmpPath, finalPath); err != nil {
			if errors.Is(err, os.ErrExist) {
				return nil, backupOutputExists(finalPath)
			}
			return nil, fmt.Errorf("publish snapshot to %q: %w", finalPath, err)
		}
		if err := os.Remove(tmpPath); err != nil {
			return nil, fmt.Errorf("remove published snapshot's temporary link: %w", err)
		}
	}

	if err := syncDirectory(targetDir); err != nil {
		return nil, fmt.Errorf("fsync snapshot directory %q: %w", targetDir, err)
	}
	committed = true

	var pruned []string
	if managed {
		pruned, err = pruneManagedSnapshots(targetDir, filepath.Base(finalPath), keep)
		if err != nil {
			return nil, fmt.Errorf("prune old snapshots: %w", err)
		}
	}

	// Best-effort WAL truncate checkpoint after verified snapshot publication so -wal
	// does not remain bloated indefinitely on disk.
	_, _ = CheckpointTruncatePath(ctx, srcDBPath)

	return &BackupResult{
		SnapshotPath: finalPath,
		SizeBytes:    sizeBytes,
		PrunedPaths:  pruned,
	}, nil
}

func checkBackupDestination(path string, overwrite bool) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lstat destination %q: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: destination %q is not a regular file", ErrUnsafeBackupPath, path)
	}
	if !overwrite {
		return backupOutputExists(path)
	}
	return nil
}

func backupOutputExists(path string) error {
	return fmt.Errorf("%w at %q; choose a new path or pass --overwrite with --output", ErrBackupOutputExists, path)
}

// ListCollectionRebuildItems returns all folder_items joined with their target folder,
// message archive metadata, and owning account name in deterministic order.
func ListCollectionRebuildItems(ctx context.Context, q DBTX) ([]CollectionRebuildItem, error) {
	rows, err := q.QueryContext(ctx, `
SELECT fi.folder_id, fl.path, fi.message_id, a.name,
       m.archive_rel_path, m.content_sha256, m.raw_size, fi.collection_rel_path
FROM folder_items fi
JOIN folders fl ON fl.id = fi.folder_id
JOIN messages m ON m.id = fi.message_id
JOIN accounts a ON a.id = m.account_id
ORDER BY fl.path ASC, fi.message_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list collection rebuild items: %w", err)
	}
	defer rows.Close()

	var out []CollectionRebuildItem
	for rows.Next() {
		var item CollectionRebuildItem
		if err := rows.Scan(
			&item.FolderID,
			&item.FolderPath,
			&item.MessageID,
			&item.AccountName,
			&item.ArchiveRelPath,
			&item.ContentSHA256,
			&item.RawSize,
			&item.CollectionRelPath,
		); err != nil {
			return nil, fmt.Errorf("scan collection rebuild item: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListAllArchiveVerifyItems returns every archived message's path, SHA-256, and byte size
// for full disaster-recovery verification.
func ListAllArchiveVerifyItems(ctx context.Context, q DBTX) ([]ArchiveVerifyItem, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id, archive_rel_path, content_sha256, raw_size
FROM messages
ORDER BY archive_rel_path ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list archive verify items: %w", err)
	}
	defer rows.Close()

	var out []ArchiveVerifyItem
	for rows.Next() {
		var item ArchiveVerifyItem
		if err := rows.Scan(&item.MessageID, &item.ArchiveRelPath, &item.ContentSHA256, &item.RawSize); err != nil {
			return nil, fmt.Errorf("scan archive verify item: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func verifySourceDB(absDataDir string) (string, error) {
	dataRoot, err := os.OpenRoot(absDataDir)
	if err != nil {
		return "", fmt.Errorf("open data-dir %q: %w", absDataDir, err)
	}
	defer dataRoot.Close()

	dbFI, err := dataRoot.Lstat("db")
	if err != nil {
		return "", fmt.Errorf("stat db dir: %w", err)
	}
	if dbFI.Mode()&os.ModeSymlink != 0 || !dbFI.IsDir() {
		return "", fmt.Errorf("%w: db path is not a regular directory", ErrUnsafeBackupPath)
	}
	dbRoot, err := dataRoot.OpenRoot("db")
	if err != nil {
		return "", fmt.Errorf("open db dir root: %w", err)
	}
	defer dbRoot.Close()

	fileFI, err := dbRoot.Lstat("mailhub.sqlite")
	if err != nil {
		return "", fmt.Errorf("stat source sqlite db: %w", err)
	}
	if fileFI.Mode()&os.ModeSymlink != 0 || !fileFI.Mode().IsRegular() {
		return "", fmt.Errorf("%w: source db mailhub.sqlite is not a regular file", ErrUnsafeBackupPath)
	}
	return filepath.Join(absDataDir, "db", "mailhub.sqlite"), nil
}

func ensureSnapshotsDir(absDataDir string) (string, error) {
	dataRoot, err := os.OpenRoot(absDataDir)
	if err != nil {
		return "", fmt.Errorf("open data-dir %q: %w", absDataDir, err)
	}
	defer dataRoot.Close()

	dbRoot, err := dataRoot.OpenRoot("db")
	if err != nil {
		return "", fmt.Errorf("open db root: %w", err)
	}
	defer dbRoot.Close()

	fi, err := dbRoot.Lstat("snapshots")
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := dbRoot.Mkdir("snapshots", 0o750); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return "", fmt.Errorf("create db/snapshots dir: %w", mkErr)
		}
		fi, err = dbRoot.Lstat("snapshots")
	}
	if err != nil {
		return "", fmt.Errorf("lstat db/snapshots: %w", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return "", fmt.Errorf("%w: db/snapshots must be a regular directory", ErrUnsafeBackupPath)
	}
	return filepath.Join(absDataDir, "db", "snapshots"), nil
}

func nextManagedSnapshotPath(snapshotsDir string, nowUTC time.Time) (string, error) {
	ts := nowUTC.Format("20060102T150405Z")
	base := fmt.Sprintf("mailhub-%s.sqlite", ts)
	cand := filepath.Join(snapshotsDir, base)
	if _, err := os.Lstat(cand); errors.Is(err, os.ErrNotExist) {
		return cand, nil
	}
	// Monotonic sub-second collision disambiguator ('_' > '.' preserves chronological sort order).
	for i := 1; i <= 999; i++ {
		name := fmt.Sprintf("mailhub-%s_%02d.sqlite", ts, i)
		cand = filepath.Join(snapshotsDir, name)
		if _, err := os.Lstat(cand); errors.Is(err, os.ErrNotExist) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("too many snapshots created in the same second %s", ts)
}

func resolveSafeOutputDir(absDataDir, srcDBPath, rawDir string) (string, error) {
	raw := strings.TrimSpace(rawDir)
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: empty or NUL output dir", ErrUnsafeBackupPath)
	}
	for _, seg := range strings.FieldsFunc(raw, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal segment '..' rejected in %q", ErrUnsafeBackupPath, rawDir)
		}
	}

	absDir, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve output dir: %w", err)
	}

	if fi, err := os.Lstat(absDir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: output dir %q is a symlink", ErrUnsafeBackupPath, rawDir)
		}
		if !fi.IsDir() {
			return "", fmt.Errorf("%w: output dir %q is not a directory", ErrUnsafeBackupPath, rawDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("lstat output dir %q: %w", rawDir, err)
	}

	if err := verifyResolvedDirNotProtected(absDataDir, srcDBPath, absDir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(absDir, 0o750); err != nil {
		return "", fmt.Errorf("create output dir: %w", err)
	}
	if fi, err := os.Lstat(absDir); err != nil {
		return "", fmt.Errorf("lstat created output dir %q: %w", rawDir, err)
	} else if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return "", fmt.Errorf("%w: output dir %q must be a regular directory", ErrUnsafeBackupPath, rawDir)
	}
	if err := verifyResolvedDirNotProtected(absDataDir, srcDBPath, absDir); err != nil {
		return "", err
	}
	return absDir, nil
}

func verifyResolvedDirNotProtected(absDataDir, srcDBPath, absDir string) error {
	if err := verifyResolvedTargetNotProtected(absDataDir, srcDBPath, absDir); err != nil {
		return err
	}
	canonDataDir := canonicalizeBestEffort(absDataDir)
	canonDir := canonicalizeBestEffort(absDir)
	canonDBDir := filepath.Join(canonDataDir, "db")
	if canonDir == canonDataDir || canonDir == canonDBDir {
		return fmt.Errorf("%w: output dir %q must not be data-dir or db root directly", ErrUnsafeBackupPath, absDir)
	}
	return nil
}

func resolveSafeOutputPath(absDataDir, srcDBPath, rawOutput string) (string, error) {
	raw := strings.TrimSpace(rawOutput)
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: empty or NUL output path", ErrUnsafeBackupPath)
	}
	if strings.HasSuffix(raw, "/") || strings.HasSuffix(raw, `\`) {
		return "", fmt.Errorf("%w: output path must reference a file, not a directory: %q", ErrUnsafeBackupPath, rawOutput)
	}
	// Strictly reject any '..' traversal segment before filepath.Clean/Abs can hide it.
	for _, seg := range strings.FieldsFunc(raw, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal segment '..' rejected in %q", ErrUnsafeBackupPath, rawOutput)
		}
	}

	absOut, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve output path: %w", err)
	}
	base := filepath.Base(absOut)
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return "", fmt.Errorf("%w: invalid output filename in %q", ErrUnsafeBackupPath, rawOutput)
	}

	if fi, err := os.Lstat(absOut); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: output path %q is a symlink", ErrUnsafeBackupPath, rawOutput)
		}
		if fi.IsDir() {
			return "", fmt.Errorf("%w: output path %q is a directory", ErrUnsafeBackupPath, rawOutput)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("lstat output path %q: %w", rawOutput, err)
	}

	if err := verifyResolvedTargetNotProtected(absDataDir, srcDBPath, absOut); err != nil {
		return "", err
	}
	return absOut, nil
}

func verifyResolvedTargetNotProtected(absDataDir, srcDBPath, absOut string) error {
	canonDataDir := canonicalizeBestEffort(absDataDir)
	canonSrcDB := canonicalizeBestEffort(srcDBPath)
	canonOut := canonicalizeBestEffort(absOut)

	for _, forbidden := range []string{canonSrcDB, canonSrcDB + "-wal", canonSrcDB + "-shm", canonSrcDB + "-journal"} {
		if canonOut == forbidden {
			return fmt.Errorf("%w: output path cannot overwrite live sqlite file %q", ErrUnsafeBackupPath, absOut)
		}
	}
	for _, protectedSub := range []string{"archive", "collections", "drafts", "tmp"} {
		protDir := filepath.Join(canonDataDir, protectedSub)
		if canonOut == protDir || strings.HasPrefix(canonOut, protDir+string(filepath.Separator)) {
			return fmt.Errorf("%w: output path cannot write inside protected storage dir %s/", ErrUnsafeBackupPath, protectedSub)
		}
	}
	return nil
}

func canonicalizeBestEffort(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved
	}
	// Resolve existing ancestor directory and re-append non-existent suffix segments.
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...)
		}
	}
}

func vacuumIntoTemp(ctx context.Context, srcDBPath, tmpSnapPath string) error {
	u := &url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(srcDBPath),
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(15000)")
	u.RawQuery = q.Encode()

	sqlDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		return fmt.Errorf("open source sqlite for backup: %w", err)
	}
	defer sqlDB.Close()

	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if err := sqlDB.PingContext(ctx); err != nil {
		return fmt.Errorf("ping source sqlite for backup: %w", err)
	}
	if _, err := sqlDB.ExecContext(ctx, "PRAGMA busy_timeout = 15000"); err != nil {
		return fmt.Errorf("set busy_timeout for backup: %w", err)
	}
	if _, err := sqlDB.ExecContext(ctx, "VACUUM INTO ?", tmpSnapPath); err != nil {
		return fmt.Errorf("execute VACUUM INTO: %w", err)
	}
	return nil
}

func syncFileAndSize(filePath string) (int64, error) {
	f, err := os.OpenFile(filePath, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	fi, statErr := f.Stat()
	syncErr := f.Sync()
	closeErr := f.Close()
	if statErr != nil {
		return 0, statErr
	}
	if syncErr != nil {
		return 0, syncErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	return fi.Size(), nil
}

func syncDirectory(dirPath string) error {
	d, err := os.Open(dirPath)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func pruneManagedSnapshots(snapshotsDir, keepFilename string, keep int) ([]string, error) {
	if keep < 1 {
		return nil, nil
	}
	entries, err := os.ReadDir(snapshotsDir)
	if err != nil {
		return nil, err
	}

	var managed []string
	for _, entry := range entries {
		name := entry.Name()
		if !managedSnapshotPattern.MatchString(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		managed = append(managed, name)
	}

	sort.Strings(managed)
	if len(managed) <= keep {
		return nil, nil
	}

	toDelete := managed[:len(managed)-keep]
	var pruned []string
	for _, name := range toDelete {
		if name == keepFilename {
			continue
		}
		full := filepath.Join(snapshotsDir, name)
		if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
			return pruned, fmt.Errorf("remove old snapshot %q: %w", full, err)
		}
		pruned = append(pruned, full)
	}
	if len(pruned) > 0 {
		if err := syncDirectory(snapshotsDir); err != nil {
			return pruned, fmt.Errorf("fsync snapshots dir after prune: %w", err)
		}
	}
	return pruned, nil
}
