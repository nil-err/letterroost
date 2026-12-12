package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
)

// ArchiveCategory controls the canonical path layout under archive/.
type ArchiveCategory string

const (
	CategoryNormal     ArchiveCategory = "normal"
	CategorySent       ArchiveCategory = "sent"
	CategoryLegacyTemp ArchiveCategory = "legacy_temp"
)

var (
	ErrInvalidPath        = errors.New("invalid or unsafe storage path")
	ErrArchiveMissing     = errors.New("archive file missing")
	ErrArchiveCorrupted   = errors.New("archive integrity verification failed")
	ErrCollectionConflict = errors.New("collection target conflicts with different content")
	ErrAttachmentTooLarge = errors.New("attachment exceeds maximum allowed size")
)

// TempWriteResult describes an fsynced temporary .eml file staged in tmp/.
type TempWriteResult struct {
	TmpPath string
	SHA256  string
	Size    int64
}

// Manager manages immutable .eml files under <dataDir>/{tmp,archive,collections,drafts}
// using Go 1.24 os.Root directory handles to strictly confine all filesystem access
// and block symlink traversal or component substitution.
type Manager struct {
	dataDir         string
	tmpDir          string
	archiveDir      string
	collectionsDir  string
	draftsDir       string
	tmpRoot         *os.Root
	archiveRoot     *os.Root
	collectionsRoot *os.Root
	draftsRoot      *os.Root

	// Injectable link hooks for unit tests (EXDEV fallback, collision/race testing).
	linkFn        func(oldname, newname string) error
	archiveLinkFn func(oldname, newname string) error
}

// NewManager initializes the storage directory layout rooted at dataDir and opens
// confined os.Root directory handles for tmp/, archive/, and collections/.
func NewManager(dataDir string) (*Manager, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, fmt.Errorf("%w: dataDir must not be empty", ErrInvalidPath)
	}
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve dataDir: %w", err)
	}
	if err := os.MkdirAll(absData, 0o750); err != nil {
		return nil, fmt.Errorf("create dataDir %q: %w", absData, err)
	}

	dataRoot, err := os.OpenRoot(absData)
	if err != nil {
		return nil, fmt.Errorf("open dataDir root %q: %w", absData, err)
	}
	defer dataRoot.Close()

	openChildRoot := func(name string) (*os.Root, error) {
		fi, err := dataRoot.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := dataRoot.Mkdir(name, 0o750); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return nil, fmt.Errorf("mkdir %q: %w", name, mkErr)
			}
			fi, err = dataRoot.Lstat(name)
		}
		if err != nil {
			return nil, fmt.Errorf("lstat %q: %w", name, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: storage root %q must not be a symlink", ErrInvalidPath, name)
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("%w: storage root %q is not a directory", ErrInvalidPath, name)
		}
		r, err := dataRoot.OpenRoot(name)
		if err != nil {
			return nil, fmt.Errorf("open child root %q: %w", name, err)
		}
		return r, nil
	}

	tmpRoot, err := openChildRoot("tmp")
	if err != nil {
		return nil, err
	}
	archiveRoot, err := openChildRoot("archive")
	if err != nil {
		_ = tmpRoot.Close()
		return nil, err
	}
	collectionsRoot, err := openChildRoot("collections")
	if err != nil {
		_ = tmpRoot.Close()
		_ = archiveRoot.Close()
		return nil, err
	}
	draftsRoot, err := openChildRoot("drafts")
	if err != nil {
		_ = tmpRoot.Close()
		_ = archiveRoot.Close()
		_ = collectionsRoot.Close()
		return nil, err
	}
	_ = syncDirInRoot(dataRoot, ".")

	return &Manager{
		dataDir:         absData,
		tmpDir:          filepath.Join(absData, "tmp"),
		archiveDir:      filepath.Join(absData, "archive"),
		collectionsDir:  filepath.Join(absData, "collections"),
		draftsDir:       filepath.Join(absData, "drafts"),
		tmpRoot:         tmpRoot,
		archiveRoot:     archiveRoot,
		collectionsRoot: collectionsRoot,
		draftsRoot:      draftsRoot,
		linkFn:          os.Link,
		archiveLinkFn:   os.Link,
	}, nil
}

// Close releases the underlying os.Root directory handles.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	var firstErr error
	for _, r := range []*os.Root{m.tmpRoot, m.archiveRoot, m.collectionsRoot, m.draftsRoot} {
		if r != nil {
			if err := r.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// DataDir returns the resolved absolute root directory.
func (m *Manager) DataDir() string {
	return m.dataDir
}

// CollectionLinkFilename constructs a per-message isolated filename under collections/
// so messages from different accounts sharing the same timestamp and content never collide.
func CollectionLinkFilename(accountName, messageID, archiveRelPath string) string {
	base := sanitizeFilenameToken(path.Base(archiveRelPath))
	if base == "" {
		base = "message.eml"
	}
	accTok := sanitizeFilenameToken(accountName)
	msgTok := sanitizeFilenameToken(messageID)
	var parts []string
	if accTok != "" {
		parts = append(parts, accTok)
	}
	if msgTok != "" {
		parts = append(parts, msgTok)
	}
	parts = append(parts, base)
	return strings.Join(parts, "_")
}

func sanitizeFilenameToken(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "." || raw == ".." {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch {
		case r == '/' || r == '\\' || r == 0 || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "." || out == ".." {
		return ""
	}
	return out
}

// WriteTemp streams raw RFC 5322 bytes into <dataDir>/tmp/<uuid>.eml, fsyncs the file,
// and returns its path, lowercase hex SHA-256 digest, and exact byte size.
func (m *Manager) WriteTemp(r io.Reader) (*TempWriteResult, error) {
	if r == nil {
		return nil, errors.New("nil reader")
	}
	tmpName := uuid.NewString() + ".eml"
	f, err := m.tmpRoot.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, fmt.Errorf("create temp eml: %w", err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = m.tmpRoot.Remove(tmpName)
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), r)
	if err != nil {
		return nil, fmt.Errorf("stream temp eml: %w", err)
	}
	if err := f.Sync(); err != nil {
		return nil, fmt.Errorf("fsync temp eml: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close temp eml: %w", err)
	}
	if err := syncDirInRoot(m.tmpRoot, "."); err != nil {
		return nil, fmt.Errorf("fsync tmp dir: %w", err)
	}
	cleanup = false

	return &TempWriteResult{
		TmpPath: filepath.Join(m.tmpDir, tmpName),
		SHA256:  hex.EncodeToString(h.Sum(nil)),
		Size:    n,
	}, nil
}

// OpenTemp opens a staged temporary file strictly inside <dataDir>/tmp/ for read-only recovery.
func (m *Manager) OpenTemp(tmpPath string) (*os.File, error) {
	tmpName, err := m.extractTmpName(tmpPath)
	if err != nil {
		return nil, err
	}
	if err := rejectSymlinksInRoot(m.tmpRoot, tmpName); err != nil {
		return nil, err
	}
	f, err := m.tmpRoot.Open(tmpName)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: temp path %q is not a regular file", ErrInvalidPath, tmpPath)
	}
	return f, nil
}

// DiscardTemp safely deletes a staged temp file strictly inside <dataDir>/tmp/.
func (m *Manager) DiscardTemp(tmpPath string) error {
	if tmpPath == "" {
		return nil
	}
	tmpName, err := m.extractTmpName(tmpPath)
	if err != nil {
		return err
	}
	fi, err := m.tmpRoot.Lstat(tmpName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: temp path %q is not a regular file", ErrInvalidPath, tmpPath)
	}
	err = m.tmpRoot.Remove(tmpName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// CommitArchive atomically publishes tmpPath into its immutable destination under archive/
// without ever overwriting an existing different file, and fsyncs all ancestor directories
// bottom-up up to archive/ (including on idempotent same-digest reuse).
//
// Destination layout (returned as slash-normalized relative path from dataDir):
//   - CategoryNormal:     archive/<Account>/<YYYY>/<YYYY-MM>/<YYYYMMDDTHHMMSSZ>_<sha8>.eml
//   - CategorySent:       archive/<Account>/Sent/<YYYY>/<YYYY-MM>/<YYYYMMDDTHHMMSSZ>_<sha8>.eml
//   - CategoryLegacyTemp: archive/_legacy_temp/<Account>/<YYYY>/<YYYY-MM>/<YYYYMMDDTHHMMSSZ>_<sha8>.eml
func (m *Manager) CommitArchive(tmpPath, account string, category ArchiveCategory, dateUTC time.Time, sumSHA256 string) (string, error) {
	tmpName, err := m.extractTmpName(tmpPath)
	if err != nil {
		return "", fmt.Errorf("validate tmpPath: %w", err)
	}
	tmpInfo, err := m.tmpRoot.Lstat(tmpName)
	if err != nil {
		return "", fmt.Errorf("stat tmp file: %w", err)
	}
	if tmpInfo.Mode()&os.ModeSymlink != 0 || !tmpInfo.Mode().IsRegular() {
		return "", fmt.Errorf("%w: tmpPath is not a regular file", ErrInvalidPath)
	}
	expectedSize := tmpInfo.Size()

	cleanAccount, err := validateSingleSegment(account)
	if err != nil {
		return "", fmt.Errorf("invalid account %q: %w", account, err)
	}
	sumSHA256, err = validateSHA256(sumSHA256)
	if err != nil {
		return "", err
	}
	if dateUTC.IsZero() {
		dateUTC = time.Now().UTC()
	} else {
		dateUTC = dateUTC.UTC()
	}

	year := dateUTC.Format("2006")
	yearMonth := dateUTC.Format("2006-01")
	ts := dateUTC.Format("20060102T150405Z")

	var subPrefix []string
	switch category {
	case CategoryNormal, "":
		subPrefix = []string{cleanAccount, year, yearMonth}
	case CategorySent:
		subPrefix = []string{cleanAccount, "Sent", year, yearMonth}
	case CategoryLegacyTemp:
		subPrefix = []string{"_legacy_temp", cleanAccount, year, yearMonth}
	default:
		return "", fmt.Errorf("unsupported archive category %q", category)
	}

	parentSub := path.Join(subPrefix...)
	if err := mkdirAllInRoot(m.archiveRoot, parentSub, 0o750); err != nil {
		return "", fmt.Errorf("create archive dirs %q: %w", parentSub, err)
	}

	// Deterministic candidate names: start with <ts>_<sha8>.eml, disambiguate with full SHA-256 on collision.
	candidates := []string{
		path.Join(parentSub, fmt.Sprintf("%s_%s.eml", ts, sumSHA256[:8])),
		path.Join(parentSub, fmt.Sprintf("%s_%s.eml", ts, sumSHA256)),
	}
	tmpAbs := filepath.Join(m.tmpDir, tmpName)

	for _, candSub := range candidates {
		destAbs := filepath.Join(m.archiveDir, filepath.FromSlash(candSub))

		linkErr := m.archiveLinkFn(tmpAbs, destAbs)
		if errors.Is(linkErr, syscall.EXDEV) {
			// Cross-device fallback: stage verified temp file inside archiveRoot, then atomic non-overwriting os.Link.
			linkErr = copyTmpToArchiveNoOverwrite(m.tmpRoot, tmpName, sumSHA256, expectedSize, m.archiveRoot, m.archiveDir, candSub)
		}

		if linkErr == nil {
			// Atomic non-overwriting publish succeeded; remove temp file and persist full directory tree bottom-up.
			_ = m.tmpRoot.Remove(tmpName)
			_ = syncDirInRoot(m.tmpRoot, ".")
			if err := syncDirTreeInRoot(m.archiveRoot, parentSub); err != nil {
				return "", fmt.Errorf("fsync archive dir tree: %w", err)
			}
			return path.Join("archive", candSub), nil
		}

		if errors.Is(linkErr, os.ErrExist) {
			// Target already exists: strictly verify via archiveRoot (no symlinks allowed).
			if err := rejectSymlinksInRoot(m.archiveRoot, candSub); err != nil {
				return "", fmt.Errorf("existing archive target unsafe: %w", err)
			}
			existingSum, existingSize, herr := hashFileInRoot(m.archiveRoot, candSub)
			if herr != nil {
				return "", fmt.Errorf("verify existing archive target %q: %w", candSub, herr)
			}
			if existingSum == sumSHA256 && existingSize == expectedSize {
				// Exact same immutable content: reuse safely, clean up temp, and STILL fsync directory chain.
				_ = m.tmpRoot.Remove(tmpName)
				_ = syncDirInRoot(m.tmpRoot, ".")
				if err := syncDirTreeInRoot(m.archiveRoot, parentSub); err != nil {
					return "", fmt.Errorf("fsync archive dir tree on reuse: %w", err)
				}
				return path.Join("archive", candSub), nil
			}
			// Different content at the short-hash filename: never overwrite; try full-SHA candidate.
			continue
		}

		return "", fmt.Errorf("atomic publish to archive %q: %w", candSub, linkErr)
	}

	return "", fmt.Errorf("archive path collision for %q after deterministic disambiguation", parentSub)
}

// VerifyArchive performs the mandatory pre-expunge integrity verification strictly inside archiveRoot:
// rejects any symlink component, verifies regular file + exact size + exact SHA-256 via the open fd.
func (m *Manager) VerifyArchive(relPath, expectedSHA256 string, expectedSize int64) error {
	expectedSHA256, err := validateSHA256(expectedSHA256)
	if err != nil {
		return err
	}
	subPath, err := extractSubPath(relPath, "archive")
	if err != nil {
		return err
	}
	if err := rejectSymlinksInRoot(m.archiveRoot, subPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrArchiveMissing, relPath)
		}
		return err
	}

	f, err := m.archiveRoot.Open(subPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrArchiveMissing, relPath)
		}
		return fmt.Errorf("open archive %q: %w", relPath, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat archive %q: %w", relPath, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrArchiveCorrupted, relPath)
	}
	if fi.Size() != expectedSize {
		return fmt.Errorf("%w: %s size mismatch (disk=%d, expected=%d)", ErrArchiveCorrupted, relPath, fi.Size(), expectedSize)
	}

	h := sha256.New()
	actualSize, err := io.Copy(h, f)
	if err != nil {
		return fmt.Errorf("hash archive %q: %w", relPath, err)
	}
	actualSHA256 := hex.EncodeToString(h.Sum(nil))
	if actualSize != expectedSize || actualSHA256 != expectedSHA256 {
		return fmt.Errorf("%w: %s digest mismatch (disk=%s, expected=%s)", ErrArchiveCorrupted, relPath, actualSHA256, expectedSHA256)
	}
	return nil
}

// OpenArchive opens an immutable .eml file strictly inside archiveRoot for read-only inspection.
func (m *Manager) OpenArchive(relPath string) (*os.File, error) {
	subPath, err := extractSubPath(relPath, "archive")
	if err != nil {
		return nil, err
	}
	if err := rejectSymlinksInRoot(m.archiveRoot, subPath); err != nil {
		return nil, err
	}
	f, err := m.archiveRoot.Open(subPath)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidPath, relPath)
	}
	return f, nil
}

// EnsureCollectionLink creates a hard link (falling back to verified copy on EXDEV) under
// collections/<folderPath>/<linkFilename> pointing to the immutable archive original.
// All directory traversal and verification are strictly confined by archiveRoot and collectionsRoot.
// If the destination already exists, it MUST match the source by os.SameFile or full SHA-256;
// otherwise an explicit conflict error is returned.
func (m *Manager) EnsureCollectionLink(archiveRelPath, folderPath, linkFilename string) (string, error) {
	archSub, err := extractSubPath(archiveRelPath, "archive")
	if err != nil {
		return "", fmt.Errorf("validate archiveRelPath: %w", err)
	}
	if err := rejectSymlinksInRoot(m.archiveRoot, archSub); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: %s", ErrArchiveMissing, archiveRelPath)
		}
		return "", fmt.Errorf("validate archiveRelPath: %w", err)
	}

	srcFile, err := m.archiveRoot.Open(archSub)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: %s", ErrArchiveMissing, archiveRelPath)
		}
		return "", fmt.Errorf("open source archive: %w", err)
	}
	srcInfo, err := srcFile.Stat()
	if err != nil {
		_ = srcFile.Close()
		return "", fmt.Errorf("stat source archive: %w", err)
	}
	if !srcInfo.Mode().IsRegular() {
		_ = srcFile.Close()
		return "", fmt.Errorf("%w: source archive is not a regular file", ErrArchiveCorrupted)
	}
	srcHash := sha256.New()
	srcSize, err := io.Copy(srcHash, srcFile)
	_ = srcFile.Close()
	if err != nil {
		return "", fmt.Errorf("hash source archive: %w", err)
	}
	srcSum := hex.EncodeToString(srcHash.Sum(nil))

	cleanFolder, err := validateRelativeMultiSegment(folderPath)
	if err != nil {
		return "", fmt.Errorf("invalid folderPath %q: %w", folderPath, err)
	}
	if strings.TrimSpace(linkFilename) == "" {
		linkFilename = path.Base(archSub)
	}
	cleanName, err := validateSingleSegment(linkFilename)
	if err != nil {
		return "", fmt.Errorf("invalid linkFilename %q: %w", linkFilename, err)
	}

	if err := mkdirAllInRoot(m.collectionsRoot, cleanFolder, 0o750); err != nil {
		return "", fmt.Errorf("create collection dir %q: %w", cleanFolder, err)
	}

	dstSub := path.Join(cleanFolder, cleanName)
	colRelPath := path.Join("collections", dstSub)

	// Reject pre-existing symlink at destination before attempting link.
	if fi, lerr := m.collectionsRoot.Lstat(dstSub); lerr == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: collection destination %q is a symlink", ErrInvalidPath, colRelPath)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return "", fmt.Errorf("lstat collection destination %q: %w", colRelPath, lerr)
	}

	srcAbs := filepath.Join(m.archiveDir, filepath.FromSlash(archSub))
	dstAbs := filepath.Join(m.collectionsDir, filepath.FromSlash(dstSub))

	linkErr := m.linkFn(srcAbs, dstAbs)
	if errors.Is(linkErr, syscall.EXDEV) {
		linkErr = copyVerifiedToCollectionRoot(m.archiveRoot, archSub, srcSum, srcSize, m.collectionsRoot, m.collectionsDir, dstSub)
	}

	if linkErr != nil && !errors.Is(linkErr, os.ErrExist) {
		return "", fmt.Errorf("link collection file %q: %w", colRelPath, linkErr)
	}

	// Mandatory post-link / EEXIST verification strictly inside collectionsRoot:
	// target MUST be a non-symlink regular file matching either same inode (os.SameFile)
	// or exact full SHA-256 + byte length. Size-only collisions are strictly rejected.
	if err := verifyCollectionTargetInRoot(m.collectionsRoot, dstSub, colRelPath, srcInfo, srcSum, srcSize); err != nil {
		return "", err
	}

	if err := syncDirTreeInRoot(m.collectionsRoot, cleanFolder); err != nil {
		return "", fmt.Errorf("fsync collection dir tree: %w", err)
	}

	return colRelPath, nil
}

// RemoveCollectionLink removes a regular file strictly inside collectionsRoot.
// Any path outside collections/ or traversing through a symlink is strictly rejected
// without ever touching archive/ originals.
func (m *Manager) RemoveCollectionLink(collectionRelPath string) error {
	subPath, err := extractSubPath(collectionRelPath, "collections")
	if err != nil {
		return err
	}
	if err := rejectParentSymlinksInRoot(m.collectionsRoot, subPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	fi, err := m.collectionsRoot.Lstat(subPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lstat collection link %q: %w", collectionRelPath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: refusing to follow or remove symlink %q", ErrInvalidPath, collectionRelPath)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: collection target %q is not a regular file", ErrInvalidPath, collectionRelPath)
	}

	if err := m.collectionsRoot.Remove(subPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove collection link %q: %w", collectionRelPath, err)
	}

	parent := path.Dir(subPath)
	if parent == "." {
		_ = syncDirInRoot(m.collectionsRoot, ".")
	} else {
		_ = syncDirInRoot(m.collectionsRoot, parent)
	}
	return nil
}

// ResolveArchivePath validates and resolves an archive relative path strictly inside <dataDir>/archive/.
func (m *Manager) ResolveArchivePath(relPath string) (string, error) {
	subPath, err := extractSubPath(relPath, "archive")
	if err != nil {
		return "", err
	}
	if err := rejectParentSymlinksInRoot(m.archiveRoot, subPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if fi, err := m.archiveRoot.Lstat(subPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: archive target %q is a symlink", ErrInvalidPath, relPath)
	}
	return filepath.Join(m.archiveDir, filepath.FromSlash(subPath)), nil
}

// ResolveCollectionPath validates and resolves a collection relative path strictly inside <dataDir>/collections/.
func (m *Manager) ResolveCollectionPath(relPath string) (string, error) {
	subPath, err := extractSubPath(relPath, "collections")
	if err != nil {
		return "", err
	}
	if err := rejectParentSymlinksInRoot(m.collectionsRoot, subPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if fi, err := m.collectionsRoot.Lstat(subPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: collection target %q is a symlink", ErrInvalidPath, relPath)
	}
	return filepath.Join(m.collectionsDir, filepath.FromSlash(subPath)), nil
}

func (m *Manager) extractTmpName(tmpPath string) (string, error) {
	if tmpPath == "" || strings.ContainsRune(tmpPath, 0) {
		return "", fmt.Errorf("%w: empty or NUL tmpPath", ErrInvalidPath)
	}
	absCand, err := filepath.Abs(tmpPath)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidPath, err)
	}
	rel, err := filepath.Rel(m.tmpDir, absCand)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidPath, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.ContainsAny(rel, `/\`) {
		return "", fmt.Errorf("%w: %q is outside tmp/", ErrInvalidPath, tmpPath)
	}
	return rel, nil
}

func extractSubPath(relPath, requiredPrefix string) (string, error) {
	if relPath == "" || strings.ContainsRune(relPath, 0) || strings.Contains(relPath, `\`) {
		return "", fmt.Errorf("%w: %q", ErrInvalidPath, relPath)
	}
	if strings.HasPrefix(relPath, "/") || filepath.IsAbs(relPath) {
		return "", fmt.Errorf("%w: absolute path rejected: %q", ErrInvalidPath, relPath)
	}
	parts := strings.Split(relPath, "/")
	if len(parts) < 2 || parts[0] != requiredPrefix {
		return "", fmt.Errorf("%w: must stay within %s/: %q", ErrInvalidPath, requiredPrefix, relPath)
	}
	for _, seg := range parts[1:] {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: unsafe segment in %q", ErrInvalidPath, relPath)
		}
	}
	return path.Join(parts[1:]...), nil
}

func rejectParentSymlinksInRoot(root *os.Root, subPath string) error {
	parts := strings.Split(subPath, "/")
	if len(parts) <= 1 {
		return nil
	}
	for i := 1; i < len(parts); i++ {
		prefix := path.Join(parts[:i]...)
		fi, err := root.Lstat(prefix)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink directory component rejected: %q", ErrInvalidPath, prefix)
		}
		if !fi.IsDir() {
			return fmt.Errorf("%w: non-directory parent component: %q", ErrInvalidPath, prefix)
		}
	}
	return nil
}

func rejectSymlinksInRoot(root *os.Root, subPath string) error {
	if err := rejectParentSymlinksInRoot(root, subPath); err != nil {
		return err
	}
	fi, err := root.Lstat(subPath)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: symlink file rejected: %q", ErrInvalidPath, subPath)
	}
	return nil
}

func mkdirAllInRoot(root *os.Root, relDir string, perm os.FileMode) error {
	if relDir == "" || relDir == "." {
		return nil
	}
	parts := strings.Split(relDir, "/")
	for i := 1; i <= len(parts); i++ {
		cur := path.Join(parts[:i]...)
		fi, err := root.Lstat(cur)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: symlink directory component rejected: %q", ErrInvalidPath, cur)
			}
			if !fi.IsDir() {
				return fmt.Errorf("%w: path component %q is not a directory", ErrInvalidPath, cur)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if mkErr := root.Mkdir(cur, perm); mkErr != nil {
			if errors.Is(mkErr, os.ErrExist) {
				fi2, lerr := root.Lstat(cur)
				if lerr != nil {
					return lerr
				}
				if fi2.Mode()&os.ModeSymlink != 0 || !fi2.IsDir() {
					return fmt.Errorf("%w: concurrent component %q is not a regular directory", ErrInvalidPath, cur)
				}
				continue
			}
			return mkErr
		}
	}
	return nil
}

func syncDirInRoot(root *os.Root, relDir string) error {
	if relDir == "" {
		relDir = "."
	}
	d, err := root.Open(relDir)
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

// syncDirTreeInRoot fsyncs relDir and every ancestor directory bottom-up through root (".").
func syncDirTreeInRoot(root *os.Root, relDir string) error {
	cur := relDir
	for {
		if err := syncDirInRoot(root, cur); err != nil {
			return err
		}
		if cur == "" || cur == "." {
			return nil
		}
		parent := path.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

func hashFileInRoot(root *os.Root, subPath string) (string, int64, error) {
	f, err := root.Open(subPath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if !fi.Mode().IsRegular() {
		return "", 0, fmt.Errorf("%w: %q is not a regular file", ErrArchiveCorrupted, subPath)
	}

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func verifyCollectionTargetInRoot(colRoot *os.Root, dstSub, colRelPath string, srcInfo os.FileInfo, srcSum string, srcSize int64) error {
	if err := rejectSymlinksInRoot(colRoot, dstSub); err != nil {
		return err
	}
	f, err := colRoot.Open(dstSub)
	if err != nil {
		return fmt.Errorf("verify collection copy open %q: %w", colRelPath, err)
	}
	defer f.Close()

	dstInfo, err := f.Stat()
	if err != nil {
		return fmt.Errorf("verify collection copy stat %q: %w", colRelPath, err)
	}
	if !dstInfo.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", ErrCollectionConflict, colRelPath)
	}
	if os.SameFile(srcInfo, dstInfo) {
		return nil
	}
	if dstInfo.Size() != srcSize {
		return fmt.Errorf("%w: %q size=%d expected=%d", ErrCollectionConflict, colRelPath, dstInfo.Size(), srcSize)
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return fmt.Errorf("verify collection copy hash %q: %w", colRelPath, err)
	}
	dstSum := hex.EncodeToString(h.Sum(nil))
	if n != srcSize || dstSum != srcSum {
		return fmt.Errorf("%w: %q digest=%s expected=%s", ErrCollectionConflict, colRelPath, dstSum, srcSum)
	}
	return nil
}

func copyTmpToArchiveNoOverwrite(tmpRoot *os.Root, tmpName, expectedSHA string, expectedSize int64, archRoot *os.Root, archDir, dstSub string) error {
	src, err := tmpRoot.Open(tmpName)
	if err != nil {
		return err
	}
	defer src.Close()

	stageSub := path.Join(path.Dir(dstSub), ".stage-"+uuid.NewString()+".tmp")
	dst, err := archRoot.OpenFile(stageSub, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = dst.Close()
			_ = archRoot.Remove(stageSub)
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), src)
	if err != nil {
		return err
	}
	if err := dst.Sync(); err != nil {
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if n != expectedSize || hex.EncodeToString(h.Sum(nil)) != expectedSHA {
		return fmt.Errorf("%w: cross-device archive copy digest mismatch", ErrArchiveCorrupted)
	}

	stageAbs := filepath.Join(archDir, filepath.FromSlash(stageSub))
	dstAbs := filepath.Join(archDir, filepath.FromSlash(dstSub))
	if err := os.Link(stageAbs, dstAbs); err != nil {
		return err
	}
	_ = archRoot.Remove(stageSub)
	cleanup = false
	return nil
}

func copyVerifiedToCollectionRoot(archRoot *os.Root, archSub, srcSum string, srcSize int64, colRoot *os.Root, colDir, dstSub string) error {
	src, err := archRoot.Open(archSub)
	if err != nil {
		return err
	}
	defer src.Close()

	stageSub := path.Join(path.Dir(dstSub), ".copy-"+uuid.NewString()+".tmp")
	dst, err := colRoot.OpenFile(stageSub, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = dst.Close()
			_ = colRoot.Remove(stageSub)
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), src)
	if err != nil {
		return err
	}
	if err := dst.Sync(); err != nil {
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if n != srcSize || hex.EncodeToString(h.Sum(nil)) != srcSum {
		return fmt.Errorf("%w: fallback copy digest mismatch", ErrArchiveCorrupted)
	}

	stageAbs := filepath.Join(colDir, filepath.FromSlash(stageSub))
	dstAbs := filepath.Join(colDir, filepath.FromSlash(dstSub))
	if err := os.Link(stageAbs, dstAbs); err != nil {
		return err
	}
	_ = colRoot.Remove(stageSub)
	cleanup = false
	return nil
}

func validateSingleSegment(seg string) (string, error) {
	seg = strings.TrimSpace(seg)
	if seg == "" || seg == "." || seg == ".." {
		return "", ErrInvalidPath
	}
	if strings.ContainsAny(seg, `/\`) || strings.ContainsRune(seg, 0) {
		return "", ErrInvalidPath
	}
	return seg, nil
}

func validateRelativeMultiSegment(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) || strings.Contains(raw, `\`) {
		return "", ErrInvalidPath
	}
	if strings.HasPrefix(raw, "/") || filepath.IsAbs(raw) {
		return "", ErrInvalidPath
	}
	parts := strings.Split(strings.TrimSuffix(raw, "/"), "/")
	cleaned := make([]string, 0, len(parts))
	for _, seg := range parts {
		s, err := validateSingleSegment(seg)
		if err != nil {
			return "", err
		}
		cleaned = append(cleaned, s)
	}
	if len(cleaned) == 0 {
		return "", ErrInvalidPath
	}
	return path.Join(cleaned...), nil
}

func validateSHA256(sum string) (string, error) {
	sum = strings.ToLower(strings.TrimSpace(sum))
	if len(sum) != 64 {
		return "", fmt.Errorf("invalid sha256 length: %d", len(sum))
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return "", fmt.Errorf("invalid sha256 hex: %w", err)
	}
	return sum, nil
}
