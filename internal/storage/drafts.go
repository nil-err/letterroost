package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// DefaultMaxDraftAttachmentBytes is the default 25 MiB per-attachment cap for draft uploads.
const DefaultMaxDraftAttachmentBytes int64 = 25 * 1024 * 1024

// WriteDraftAttachment streams an uploaded attachment strictly inside <dataDir>/drafts/<draftID>/
// with symlink-safe os.Root confinement and a strict byte limit. Returns slash-normalized
// relative path ("drafts/<draftID>/<attID>_<sanitizedFilename>") and exact written byte size.
func (m *Manager) WriteDraftAttachment(draftID, attID, filename string, r io.Reader, maxBytes int64) (string, int64, error) {
	if r == nil {
		return "", 0, errors.New("nil attachment reader")
	}
	cleanDraft, err := validateSingleSegment(draftID)
	if err != nil {
		return "", 0, fmt.Errorf("invalid draftID %q: %w", draftID, err)
	}
	cleanAtt, err := validateSingleSegment(attID)
	if err != nil {
		return "", 0, fmt.Errorf("invalid attID %q: %w", attID, err)
	}
	if strings.ContainsAny(filename, "\r\n\x00") {
		return "", 0, fmt.Errorf("%w: filename contains control characters", ErrInvalidPath)
	}
	safeName := sanitizeFilenameToken(filename)
	if safeName == "" {
		safeName = "attachment.bin"
	}
	// Cap basename length to keep filesystem paths safe.
	if len(safeName) > 120 {
		safeName = safeName[:120]
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDraftAttachmentBytes
	}

	if err := mkdirAllInRoot(m.draftsRoot, cleanDraft, 0o750); err != nil {
		return "", 0, fmt.Errorf("create draft dir %q: %w", cleanDraft, err)
	}

	leafName := cleanAtt + "_" + safeName
	subPath := path.Join(cleanDraft, leafName)
	f, err := m.draftsRoot.OpenFile(subPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return "", 0, fmt.Errorf("create draft attachment %q: %w", subPath, err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = m.draftsRoot.Remove(subPath)
		}
	}()

	n, err := io.Copy(f, io.LimitReader(r, maxBytes+1))
	if err != nil {
		return "", 0, fmt.Errorf("stream draft attachment: %w", err)
	}
	if n > maxBytes {
		return "", 0, fmt.Errorf("%w: limit is %d bytes", ErrAttachmentTooLarge, maxBytes)
	}
	if err := f.Sync(); err != nil {
		return "", 0, fmt.Errorf("fsync draft attachment: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", 0, fmt.Errorf("close draft attachment: %w", err)
	}
	if err := syncDirTreeInRoot(m.draftsRoot, cleanDraft); err != nil {
		return "", 0, fmt.Errorf("fsync draft dir: %w", err)
	}
	cleanup = false

	return path.Join("drafts", subPath), n, nil
}

// OpenDraftAttachment opens a stored draft attachment strictly inside draftsRoot for reading.
func (m *Manager) OpenDraftAttachment(relPath string) (*os.File, error) {
	subPath, err := extractSubPath(relPath, "drafts")
	if err != nil {
		return nil, err
	}
	if err := rejectSymlinksInRoot(m.draftsRoot, subPath); err != nil {
		return nil, err
	}
	f, err := m.draftsRoot.Open(subPath)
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

// RemoveDraftAttachment removes a single uploaded draft attachment strictly inside draftsRoot.
// Never touches archive/ or collections/.
func (m *Manager) RemoveDraftAttachment(relPath string) error {
	if strings.TrimSpace(relPath) == "" {
		return nil
	}
	subPath, err := extractSubPath(relPath, "drafts")
	if err != nil {
		return err
	}
	if err := rejectParentSymlinksInRoot(m.draftsRoot, subPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	fi, err := m.draftsRoot.Lstat(subPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lstat draft attachment %q: %w", relPath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: draft attachment %q is not a regular file", ErrInvalidPath, relPath)
	}
	if err := m.draftsRoot.Remove(subPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove draft attachment %q: %w", relPath, err)
	}
	parent := path.Dir(subPath)
	if parent != "." {
		_ = syncDirInRoot(m.draftsRoot, parent)
	}
	return nil
}

// RemoveDraftDir safely deletes all regular files inside <dataDir>/drafts/<draftID>/ and the
// draft directory itself strictly within draftsRoot. Never follows symlinks or touches archive/.
func (m *Manager) RemoveDraftDir(draftID string) error {
	cleanDraft, err := validateSingleSegment(draftID)
	if err != nil {
		return fmt.Errorf("invalid draftID %q: %w", draftID, err)
	}
	fi, err := m.draftsRoot.Lstat(cleanDraft)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lstat draft dir %q: %w", cleanDraft, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: draft dir %q is not a regular directory", ErrInvalidPath, cleanDraft)
	}

	dir, err := m.draftsRoot.Open(cleanDraft)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open draft dir %q: %w", cleanDraft, err)
	}
	entries, readErr := dir.ReadDir(-1)
	_ = dir.Close()
	if readErr != nil {
		return fmt.Errorf("read draft dir %q: %w", cleanDraft, readErr)
	}
	for _, ent := range entries {
		child := path.Join(cleanDraft, ent.Name())
		cfi, cerr := m.draftsRoot.Lstat(child)
		if errors.Is(cerr, os.ErrNotExist) {
			continue
		}
		if cerr != nil {
			return cerr
		}
		if cfi.Mode()&os.ModeSymlink != 0 || !cfi.Mode().IsRegular() {
			return fmt.Errorf("%w: unexpected non-regular entry %q in draft dir", ErrInvalidPath, child)
		}
		if rerr := m.draftsRoot.Remove(child); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
	}
	if err := m.draftsRoot.Remove(cleanDraft); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove draft dir %q: %w", cleanDraft, err)
	}
	_ = syncDirInRoot(m.draftsRoot, ".")
	return nil
}
