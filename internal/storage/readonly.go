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
)

// ReadOnlyInspector verifies immutable archive originals and inspects collection links
// without creating or modifying any directories or files under dataDir.
type ReadOnlyInspector struct {
	dataDir         string
	archiveRoot     *os.Root
	collectionsRoot *os.Root
}

// NewReadOnlyInspector opens confined read-only os.Root handles for archive/ (required)
// and collections/ (optional if not yet created, e.g. during a dry-run restore check).
func NewReadOnlyInspector(dataDir string) (*ReadOnlyInspector, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, fmt.Errorf("%w: dataDir must not be empty", ErrInvalidPath)
	}
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve dataDir: %w", err)
	}
	dataRoot, err := os.OpenRoot(absData)
	if err != nil {
		return nil, fmt.Errorf("open dataDir root %q: %w", absData, err)
	}
	defer dataRoot.Close()

	openExisting := func(name string, required bool) (*os.Root, error) {
		fi, err := dataRoot.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			if !required {
				return nil, nil
			}
			return nil, fmt.Errorf("%w: storage root %q not found", ErrArchiveMissing, name)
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

	archiveRoot, err := openExisting("archive", true)
	if err != nil {
		return nil, err
	}
	collectionsRoot, err := openExisting("collections", false)
	if err != nil {
		_ = archiveRoot.Close()
		return nil, err
	}

	return &ReadOnlyInspector{
		dataDir:         absData,
		archiveRoot:     archiveRoot,
		collectionsRoot: collectionsRoot,
	}, nil
}

// Close releases underlying os.Root handles.
func (r *ReadOnlyInspector) Close() error {
	if r == nil {
		return nil
	}
	var firstErr error
	for _, root := range []*os.Root{r.archiveRoot, r.collectionsRoot} {
		if root != nil {
			if err := root.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// VerifyArchive performs the exact same strict integrity verification as Manager.VerifyArchive
// without creating any directories or files.
func (r *ReadOnlyInspector) VerifyArchive(relPath, expectedSHA256 string, expectedSize int64) error {
	f, err := r.OpenVerifiedArchive(relPath, expectedSHA256, expectedSize)
	if err != nil {
		return err
	}
	return f.Close()
}

// OpenVerifiedArchive verifies archive integrity (path confinement, no symlinks, regular file,
// exact size, and exact SHA-256) strictly inside archiveRoot without creating or modifying any files,
// and returns the verified open file handle rewound to offset 0 for read-only consumption.
func (r *ReadOnlyInspector) OpenVerifiedArchive(relPath, expectedSHA256 string, expectedSize int64) (*os.File, error) {
	expectedSHA256, err := validateSHA256(expectedSHA256)
	if err != nil {
		return nil, err
	}
	subPath, err := extractSubPath(relPath, "archive")
	if err != nil {
		return nil, err
	}
	if err := rejectSymlinksInRoot(r.archiveRoot, subPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrArchiveMissing, relPath)
		}
		return nil, err
	}

	f, err := r.archiveRoot.Open(subPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrArchiveMissing, relPath)
		}
		return nil, fmt.Errorf("open archive %q: %w", relPath, err)
	}

	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
		}
	}()

	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat archive %q: %w", relPath, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrArchiveCorrupted, relPath)
	}
	if fi.Size() != expectedSize {
		return nil, fmt.Errorf("%w: %s size mismatch (disk=%d, expected=%d)", ErrArchiveCorrupted, relPath, fi.Size(), expectedSize)
	}

	h := sha256.New()
	actualSize, err := io.Copy(h, f)
	if err != nil {
		return nil, fmt.Errorf("hash archive %q: %w", relPath, err)
	}
	actualSHA256 := hex.EncodeToString(h.Sum(nil))
	if actualSize != expectedSize || actualSHA256 != expectedSHA256 {
		return nil, fmt.Errorf("%w: %s digest mismatch (disk=%s, expected=%s)", ErrArchiveCorrupted, relPath, actualSHA256, expectedSHA256)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind archive %q: %w", relPath, err)
	}
	ok = true
	return f, nil
}

// InspectCollectionLink checks whether collections/<folderPath>/<linkFilename> already exists
// and matches the archive original (by inode or exact SHA-256), without mutating the filesystem.
func (r *ReadOnlyInspector) InspectCollectionLink(archiveRelPath, folderPath, linkFilename string) (bool, string, error) {
	archSub, err := extractSubPath(archiveRelPath, "archive")
	if err != nil {
		return false, "", fmt.Errorf("validate archiveRelPath: %w", err)
	}
	if err := rejectSymlinksInRoot(r.archiveRoot, archSub); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, "", fmt.Errorf("%w: %s", ErrArchiveMissing, archiveRelPath)
		}
		return false, "", fmt.Errorf("validate archiveRelPath: %w", err)
	}

	cleanFolder, err := validateRelativeMultiSegment(folderPath)
	if err != nil {
		return false, "", fmt.Errorf("invalid folderPath %q: %w", folderPath, err)
	}
	if strings.TrimSpace(linkFilename) == "" {
		linkFilename = path.Base(archSub)
	}
	cleanName, err := validateSingleSegment(linkFilename)
	if err != nil {
		return false, "", fmt.Errorf("invalid linkFilename %q: %w", linkFilename, err)
	}

	dstSub := path.Join(cleanFolder, cleanName)
	colRelPath := path.Join("collections", dstSub)
	if r.collectionsRoot == nil {
		return false, colRelPath, nil
	}

	if err := rejectParentSymlinksInRoot(r.collectionsRoot, dstSub); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, colRelPath, nil
		}
		return false, "", err
	}
	fi, err := r.collectionsRoot.Lstat(dstSub)
	if errors.Is(err, os.ErrNotExist) {
		return false, colRelPath, nil
	}
	if err != nil {
		return false, "", fmt.Errorf("lstat collection link %q: %w", colRelPath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return false, "", fmt.Errorf("%w: collection destination %q is a symlink", ErrInvalidPath, colRelPath)
	}

	srcFile, err := r.archiveRoot.Open(archSub)
	if err != nil {
		return false, "", fmt.Errorf("open archive %q: %w", archiveRelPath, err)
	}
	srcInfo, serr := srcFile.Stat()
	if serr != nil {
		_ = srcFile.Close()
		return false, "", fmt.Errorf("stat archive %q: %w", archiveRelPath, serr)
	}
	h := sha256.New()
	srcSize, herr := io.Copy(h, srcFile)
	_ = srcFile.Close()
	if herr != nil {
		return false, "", fmt.Errorf("hash archive %q: %w", archiveRelPath, herr)
	}
	srcSum := hex.EncodeToString(h.Sum(nil))

	if err := verifyCollectionTargetInRoot(r.collectionsRoot, dstSub, colRelPath, srcInfo, srcSum, srcSize); err != nil {
		return false, "", err
	}
	return true, colRelPath, nil
}

// HasCollectionLink reports whether collections/<folderPath>/<linkFilename> already exists
// as a regular non-symlink entry inside collectionsRoot.
func (m *Manager) HasCollectionLink(folderPath, linkFilename string) (bool, error) {
	cleanFolder, err := validateRelativeMultiSegment(folderPath)
	if err != nil {
		return false, fmt.Errorf("invalid folderPath %q: %w", folderPath, err)
	}
	cleanName, err := validateSingleSegment(linkFilename)
	if err != nil {
		return false, fmt.Errorf("invalid linkFilename %q: %w", linkFilename, err)
	}
	dstSub := path.Join(cleanFolder, cleanName)
	if err := rejectParentSymlinksInRoot(m.collectionsRoot, dstSub); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	fi, err := m.collectionsRoot.Lstat(dstSub)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: collection destination %q is a symlink", ErrInvalidPath, path.Join("collections", dstSub))
	}
	return fi.Mode().IsRegular(), nil
}
