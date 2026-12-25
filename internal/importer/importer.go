package importer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/storage"
)

const (
	uncategorizedAccount  = "Uncategorized"
	maxWarningSampleCount = 50
)

// Options configures a Thunderbird mbox lossless import run.
type Options struct {
	SourceDir  string
	DataDir    string
	DryRun     bool
	ReportJSON string
	ReportMD   string
	// Logical names omit the Thunderbird .sbd suffix. Never infer owners from mail headers.
	AccountRoots    map[string]string
	FolderOwners    map[string]string
	LegacyRoot      string
	CollectionsOnly bool
}

type discoveredMbox struct {
	Pass          int
	AbsPath       string
	RelPath       string
	AccountName   string
	Category      storage.ArchiveCategory
	IsSent        bool
	FolderPath    string
	FolderKind    string
	TargetSummary string
}

// Run executes the two-pass lossless Thunderbird mbox migration (or Dry-Run verification).
func Run(ctx context.Context, opts Options) (*ImportReport, error) {
	if strings.TrimSpace(opts.SourceDir) == "" {
		return nil, errors.New("source directory is required")
	}
	if strings.TrimSpace(opts.DataDir) == "" {
		return nil, errors.New("data directory is required")
	}
	absSource, err := filepath.Abs(opts.SourceDir)
	if err != nil {
		return nil, fmt.Errorf("resolve source dir: %w", err)
	}
	fi, err := os.Stat(absSource)
	if err != nil {
		return nil, fmt.Errorf("stat source dir: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("source path %q is not a directory", absSource)
	}
	absData, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data dir: %w", err)
	}

	if err := opts.validateMapping(); err != nil {
		return nil, err
	}
	pass1, pass2, err := discoverMboxFiles(absSource, opts)
	if err != nil {
		return nil, fmt.Errorf("discover mbox files: %w", err)
	}

	report := &ImportReport{
		StartedAt:      time.Now().UTC(),
		SourceDir:      absSource,
		DataDir:        absData,
		DryRun:         opts.DryRun,
		FilesScanned:   len(pass1) + len(pass2),
		AccountMonthly: make(map[string]map[string]int),
		FolderStats:    make(map[string]*FolderStat),
	}

	var store *db.Store
	var storageMgr *storage.Manager
	dbPath := filepath.Join(absData, "db", "mailhub.sqlite")

	if opts.DryRun {
		// P1-5: In dry-run mode, NEVER mutate disk, create directories/files, or trigger WAL/migrations.
		// If an existing DB file is present, open strictly read-only (mode=ro&immutable=0) and verify schema.
		if _, statErr := os.Stat(dbPath); statErr == nil {
			store, err = db.OpenReadOnly(ctx, dbPath)
			if err != nil {
				return nil, fmt.Errorf("open existing db read-only for dry-run: %w", err)
			}
			defer store.Close()
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, fmt.Errorf("stat existing db for dry-run: %w", statErr)
		}
	} else {
		storageMgr, err = storage.NewManager(absData)
		if err != nil {
			return nil, fmt.Errorf("init storage: %w", err)
		}
		defer storageMgr.Close()
		store, err = db.Open(ctx, dbPath)
		if err != nil {
			return nil, fmt.Errorf("open sqlite db: %w", err)
		}
		defer store.Close()
	}

	// Dry-run in-memory tracking tables keyed strictly by content SHA-256 (never conflating distinct raw bytes by Message-ID).
	dryByAccountSHA := make(map[string]string) // accName + "|" + sha256 -> synthetic msgKey
	dryByGlobalSHA := make(map[string]string)  // sha256 -> synthetic msgKey
	dryFolderLinks := make(map[string]map[string]bool)

	accountCache := make(map[string]*db.Account)
	accountNameByID := make(map[string]string)
	ensureAccount := func(name string) (*db.Account, error) {
		if acc, ok := accountCache[name]; ok {
			return acc, nil
		}
		// Never put unclassified mail into an older personal or connected account.
		if name == uncategorizedAccount && store != nil {
			existing, err := db.GetAccountByName(ctx, store.DB(), name)
			if err != nil && !errors.Is(err, db.ErrNotFound) {
				return nil, err
			}
			if existing != nil && (existing.Sensitivity != db.SensitivityWork || existing.AuthType != "none" || existing.EncryptedCredentials != "") {
				return nil, errors.New("Uncategorized is not a protected offline account; map unmatched mail explicitly")
			}
		}
		skel := skeletonForAccount(name)
		if opts.DryRun {
			if store != nil {
				if existing, err := db.GetAccountByName(ctx, store.DB(), name); err == nil {
					accountCache[name] = existing
					accountNameByID[existing.ID] = existing.Name
					return existing, nil
				}
			}
			skel.ID = "dry_acc_" + name
			accountCache[name] = skel
			accountNameByID[skel.ID] = skel.Name
			return skel, nil
		}
		acc, err := db.EnsureAccount(ctx, store.DB(), skel)
		if err != nil {
			return nil, err
		}
		accountCache[name] = acc
		accountNameByID[acc.ID] = acc.Name
		return acc, nil
	}
	resolveAccountName := func(accountID string) string {
		if name, ok := accountNameByID[accountID]; ok {
			return name
		}
		if store != nil {
			if acc, err := db.GetAccountByID(ctx, store.DB(), accountID); err == nil {
				accountCache[acc.Name] = acc
				accountNameByID[acc.ID] = acc.Name
				return acc.Name
			}
		}
		return accountID
	}

	recordMonthly := func(accountName string, dt time.Time) {
		ym := dt.UTC().Format("2006-01")
		if report.AccountMonthly[accountName] == nil {
			report.AccountMonthly[accountName] = make(map[string]int)
		}
		report.AccountMonthly[accountName][ym]++
	}

	recordWarning := func(relFile string, idx int, subject, warn string) {
		if warn == "" {
			return
		}
		report.ParseWarnings++
		if len(report.WarningSamples) < maxWarningSampleCount {
			report.WarningSamples = append(report.WarningSamples, WarningSample{
				SourceFile: relFile,
				Index:      idx,
				Subject:    subject,
				Warning:    warn,
			})
		}
	}

	// ---------- PASS 1: Mapped accounts (<YYYY>/<YYYY-MM>, Sent) + Legacy Temp ----------
	for _, item := range pass1 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		acc, err := ensureAccount(item.AccountName)
		if err != nil {
			return nil, fmt.Errorf("ensure account %q: %w", item.AccountName, err)
		}

		msgCount := 0
		err = streamMboxFile(item.AbsPath, func(idx int, raw io.Reader, fromDate time.Time) error {
			msgCount++
			report.SourceMessages++

			staged, parsed, cleanup, err := stageAndParse(opts.DryRun, storageMgr, raw)
			if err != nil {
				return fmt.Errorf("read %s #%d: %w", item.RelPath, idx, err)
			}
			defer cleanup()

			dateUTC := resolveDate(parsed, fromDate, item.AbsPath)

			// P1-3: Pass 1 dedup strictly by (account_id, content_sha256).
			// Never conflate distinct raw originals that happen to share the same Message-ID header.
			if opts.DryRun {
				if isDupInDryOrDB(ctx, store, acc, item.AccountName, staged.SHA256, dryByAccountSHA) {
					report.DuplicatesSkipped++
					return nil
				}
				msgKey := "dry_" + item.AccountName + "_" + staged.SHA256
				dryByAccountSHA[item.AccountName+"|"+staged.SHA256] = msgKey
				if _, exists := dryByGlobalSHA[staged.SHA256]; !exists {
					dryByGlobalSHA[staged.SHA256] = msgKey
				}
				report.EstimatedTotalBytes += staged.Size
				report.NewlyArchived++
				recordMonthly(item.AccountName, dateUTC)
				recordWarning(item.RelPath, idx, parsed.Subject, parsed.ParseWarning)
				return nil
			}

			// Live mode dedup check: strictly (account_id, content_sha256).
			if _, err := db.FindMessageByAccountSHA256(ctx, store.DB(), acc.ID, staged.SHA256); err == nil {
				report.DuplicatesSkipped++
				return nil
			} else if !errors.Is(err, db.ErrNotFound) {
				return err
			}

			// Commit immutable .eml and insert DB record atomically.
			if _, err := persistHistoricalMessage(ctx, store, storageMgr, acc, item.Category, item.IsSent, dateUTC, staged, parsed); err != nil {
				return fmt.Errorf("persist %s #%d: %w", item.RelPath, idx, err)
			}
			report.EstimatedTotalBytes += staged.Size
			report.NewlyArchived++
			recordMonthly(item.AccountName, dateUTC)
			recordWarning(item.RelPath, idx, parsed.Subject, parsed.ParseWarning)
			return nil
		})
		if err != nil {
			return nil, err
		}

		report.DirectoryMappings = append(report.DirectoryMappings, DirectoryMappingPreview{
			Pass:          1,
			SourceRelPath: item.RelPath,
			TargetSummary: item.TargetSummary,
			MessageCount:  msgCount,
		})
	}

	// ---------- PASS 2: Collections, Draft, Template, Trash ----------
	for _, item := range pass2 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fstat := &FolderStat{FolderPath: item.FolderPath}
		report.FolderStats[item.FolderPath] = fstat
		if dryFolderLinks[item.FolderPath] == nil {
			dryFolderLinks[item.FolderPath] = make(map[string]bool)
		}

		var liveFolder *db.Folder
		if !opts.DryRun {
			liveFolder, err = db.EnsureFolder(ctx, store.DB(), item.FolderPath, item.FolderKind)
			if err != nil {
				return nil, fmt.Errorf("ensure folder %q: %w", item.FolderPath, err)
			}
		}

		msgCount := 0
		err = streamMboxFile(item.AbsPath, func(idx int, raw io.Reader, fromDate time.Time) error {
			msgCount++
			fstat.SourceMessages++
			report.SourceMessages++

			staged, parsed, cleanup, err := stageAndParse(opts.DryRun, storageMgr, raw)
			if err != nil {
				return fmt.Errorf("read %s #%d: %w", item.RelPath, idx, err)
			}
			defer cleanup()

			dateUTC := resolveDate(parsed, fromDate, item.AbsPath)
			inferredAccName := opts.FolderOwners[strings.SplitN(item.FolderPath, "/", 2)[0]]
			if inferredAccName == "" {
				inferredAccName = uncategorizedAccount
			}

			if opts.DryRun {
				// P1-3: Match strictly by content_sha256 (prefer inferred account, then exact global SHA-256).
				existingKey, existingDBMsg := lookupBySHA256DryOrDB(ctx, store, inferredAccName, staged.SHA256, dryByAccountSHA, dryByGlobalSHA)
				if existingKey != "" || existingDBMsg != nil {
					if existingKey == "" && existingDBMsg != nil {
						existingKey = existingDBMsg.ID
					}
					alreadyLinked := dryFolderLinks[item.FolderPath][existingKey]
					if !alreadyLinked && existingDBMsg != nil && store != nil {
						if fl, ferr := db.GetFolderByPath(ctx, store.DB(), item.FolderPath); ferr == nil {
							if _, ierr := db.GetFolderItem(ctx, store.DB(), fl.ID, existingDBMsg.ID); ierr == nil {
								alreadyLinked = true
							}
						}
					}
					if alreadyLinked {
						report.DuplicatesSkipped++
						fstat.DuplicatesSkipped++
						return nil
					}
					dryFolderLinks[item.FolderPath][existingKey] = true
					report.CrossFolderLinked++
					fstat.CrossFolderLinked++
					return nil
				}

				// Check the same account constraints as the live import.
				if _, err := ensureAccount(inferredAccName); err != nil {
					return err
				}
				msgKey := "dry_" + inferredAccName + "_" + staged.SHA256
				dryByAccountSHA[inferredAccName+"|"+staged.SHA256] = msgKey
				if _, exists := dryByGlobalSHA[staged.SHA256]; !exists {
					dryByGlobalSHA[staged.SHA256] = msgKey
				}
				dryFolderLinks[item.FolderPath][msgKey] = true

				report.EstimatedTotalBytes += staged.Size
				report.NewlyArchived++
				report.OrphanBackfilled++
				fstat.OrphanBackfilled++
				recordMonthly(inferredAccName, dateUTC)
				recordWarning(item.RelPath, idx, parsed.Subject, parsed.ParseWarning)
				return nil
			}

			// Live mode Pass 2 (P1-3): strictly match by exact content_sha256
			// (prefer (inferredAccount, content_sha256), then exact cross-account content_sha256).
			// Never mis-link distinct content just because Message-ID matches.
			existing, err := findArchivedBySHA256(ctx, store.DB(), inferredAccName, staged.SHA256)
			if err != nil {
				return err
			}

			if existing != nil {
				ownerAccName := resolveAccountName(existing.AccountID)
				linkName := storage.CollectionLinkFilename(ownerAccName, existing.ID, existing.ArchiveRelPath)

				// Check if already linked into this folder (for strict idempotency on re-runs).
				if existingItem, ierr := db.GetFolderItem(ctx, store.DB(), liveFolder.ID, existing.ID); ierr == nil {
					if existingItem.CollectionRelPath != "" {
						linkName = filepath.Base(filepath.FromSlash(existingItem.CollectionRelPath))
					}
					if _, lerr := storageMgr.EnsureCollectionLink(existing.ArchiveRelPath, item.FolderPath, linkName); lerr != nil {
						return fmt.Errorf("ensure collection link %q: %w", item.FolderPath, lerr)
					}
					report.DuplicatesSkipped++
					fstat.DuplicatesSkipped++
					return nil
				} else if !errors.Is(ierr, db.ErrNotFound) {
					return ierr
				}

				colRel, err := storageMgr.EnsureCollectionLink(existing.ArchiveRelPath, item.FolderPath, linkName)
				if err != nil {
					return fmt.Errorf("create collection link %q: %w", item.FolderPath, err)
				}
				err = store.WithTx(ctx, func(tx *sql.Tx) error {
					return db.UpsertFolderItem(ctx, tx, &db.FolderItem{
						FolderID:          liveFolder.ID,
						MessageID:         existing.ID,
						CollectionRelPath: colRel,
						CopiedAt:          time.Now().UTC(),
						Note:              "imported:" + item.RelPath,
					})
				})
				if err != nil {
					return err
				}
				report.CrossFolderLinked++
				fstat.CrossFolderLinked++
				return nil
			}

			// Orphan message (no exact SHA-256 match in Pass 1 archive):
			// backfill into attributed account (or Uncategorized) AND link into collections/<folderPath>/.
			targetAcc, err := ensureAccount(inferredAccName)
			if err != nil {
				return fmt.Errorf("ensure orphan account %q: %w", inferredAccName, err)
			}

			msg, err := persistHistoricalMessage(ctx, store, storageMgr, targetAcc, storage.CategoryNormal, false, dateUTC, staged, parsed)
			if err != nil {
				return fmt.Errorf("backfill orphan %s #%d: %w", item.RelPath, idx, err)
			}
			linkName := storage.CollectionLinkFilename(targetAcc.Name, msg.ID, msg.ArchiveRelPath)
			colRel, err := storageMgr.EnsureCollectionLink(msg.ArchiveRelPath, item.FolderPath, linkName)
			if err != nil {
				return fmt.Errorf("link backfilled orphan %q: %w", item.FolderPath, err)
			}
			err = store.WithTx(ctx, func(tx *sql.Tx) error {
				return db.UpsertFolderItem(ctx, tx, &db.FolderItem{
					FolderID:          liveFolder.ID,
					MessageID:         msg.ID,
					CollectionRelPath: colRel,
					CopiedAt:          time.Now().UTC(),
					Note:              "backfilled:" + item.RelPath,
				})
			})
			if err != nil {
				return err
			}

			report.EstimatedTotalBytes += staged.Size
			report.NewlyArchived++
			report.OrphanBackfilled++
			fstat.OrphanBackfilled++
			recordMonthly(inferredAccName, dateUTC)
			recordWarning(item.RelPath, idx, parsed.Subject, parsed.ParseWarning)
			return nil
		})
		if err != nil {
			return nil, err
		}

		report.DirectoryMappings = append(report.DirectoryMappings, DirectoryMappingPreview{
			Pass:          2,
			SourceRelPath: item.RelPath,
			TargetSummary: item.TargetSummary,
			MessageCount:  msgCount,
		})
	}

	report.Finalize()

	if opts.ReportJSON != "" {
		if err := report.WriteJSON(opts.ReportJSON); err != nil {
			return report, err
		}
	}
	if opts.ReportMD != "" {
		if err := report.WriteMarkdown(opts.ReportMD); err != nil {
			return report, err
		}
	}

	return report, nil
}

func (opts Options) validateMapping() error {
	valid := func(name string) bool {
		return strings.TrimSpace(name) == name && name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00\r\n")
	}
	if opts.CollectionsOnly != (len(opts.AccountRoots) == 0 && opts.LegacyRoot == "") {
		return errors.New("specify account roots or a legacy root, or explicitly select collections-only")
	}
	if opts.LegacyRoot != "" && !valid(opts.LegacyRoot) {
		return errors.New("invalid legacy root")
	}
	for root, account := range opts.AccountRoots {
		if !valid(root) || !valid(account) || root == opts.LegacyRoot {
			return errors.New("invalid or overlapping account mapping")
		}
	}
	for root, account := range opts.FolderOwners {
		if !valid(root) || !valid(account) || root == opts.LegacyRoot || opts.AccountRoots[root] != "" {
			return errors.New("invalid or overlapping folder mapping")
		}
	}
	return nil
}

func discoverMboxFiles(root string, opts Options) (pass1 []discoveredMbox, pass2 []discoveredMbox, err error) {
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && p != root {
				return filepath.SkipDir
			}
			return nil
		}
		if shouldIgnoreFile(d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			// Skip 0-byte Thunderbird container stub files beside *.sbd/ directories.
			return nil
		}

		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		segs := logicalSegments(relSlash)
		if len(segs) == 0 {
			return nil
		}

		top := segs[0]
		if owner, isKnownAcc := opts.AccountRoots[top]; isKnownAcc {
			isSent := false
			for _, s := range segs[1:] {
				if strings.EqualFold(s, "Sent") {
					isSent = true
					break
				}
			}
			cat := storage.CategoryNormal
			summary := fmt.Sprintf("archive/%s/<YYYY>/<YYYY-MM>/", owner)
			if isSent {
				cat = storage.CategorySent
				summary = fmt.Sprintf("archive/%s/Sent/<YYYY>/<YYYY-MM>/", owner)
			}
			pass1 = append(pass1, discoveredMbox{
				Pass:          1,
				AbsPath:       p,
				RelPath:       relSlash,
				AccountName:   owner,
				Category:      cat,
				IsSent:        isSent,
				TargetSummary: summary,
			})
			return nil
		}

		if top == opts.LegacyRoot {
			accName := uncategorizedAccount
			if len(segs) >= 2 && opts.AccountRoots[segs[1]] != "" {
				accName = opts.AccountRoots[segs[1]]
			}
			pass1 = append(pass1, discoveredMbox{
				Pass:          1,
				AbsPath:       p,
				RelPath:       relSlash,
				AccountName:   accName,
				Category:      storage.CategoryLegacyTemp,
				TargetSummary: fmt.Sprintf("archive/_legacy_temp/%s/<YYYY>/<YYYY-MM>/", accName),
			})
			return nil
		}

		// Pass 2: Collections, Draft, Template, Trash, or other custom folders.
		folderPath := strings.Join(segs, "/")
		kind := db.FolderKindCollection
		switch strings.ToLower(top) {
		case "draft", "drafts", "template", "templates", "trash", "unsent messages":
			kind = db.FolderKindLegacy
		}
		pass2 = append(pass2, discoveredMbox{
			Pass:          2,
			AbsPath:       p,
			RelPath:       relSlash,
			FolderPath:    folderPath,
			FolderKind:    kind,
			TargetSummary: "collections/" + folderPath + "/",
		})
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	sort.Slice(pass1, func(i, j int) bool { return pass1[i].RelPath < pass1[j].RelPath })
	sort.Slice(pass2, func(i, j int) bool { return pass2[i].RelPath < pass2[j].RelPath })
	return pass1, pass2, nil
}

func shouldIgnoreFile(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	low := strings.ToLower(name)
	ignoredExts := []string{
		".msf", ".dat", ".json", ".html", ".htm", ".sqlite", ".sqlite-wal", ".sqlite-shm",
		".db", ".bak", ".tmp", ".log", ".wdseml", ".mozmsgs",
	}
	for _, ext := range ignoredExts {
		if strings.HasSuffix(low, ext) {
			return true
		}
	}
	return false
}

func logicalSegments(relSlash string) []string {
	rawSegs := strings.Split(relSlash, "/")
	out := make([]string, 0, len(rawSegs))
	for i, s := range rawSegs {
		if s == "" || s == "." {
			continue
		}
		// Strip Thunderbird ".sbd" directory suffix on intermediate segments.
		if i < len(rawSegs)-1 && strings.HasSuffix(s, ".sbd") {
			s = strings.TrimSuffix(s, ".sbd")
		}
		out = append(out, s)
	}
	return out
}

func streamMboxFile(absPath string, fn func(idx int, r io.Reader, fromDate time.Time) error) error {
	f, err := os.Open(absPath)
	if err != nil {
		return fmt.Errorf("open mbox %q: %w", absPath, err)
	}
	defer f.Close()

	mr := NewMboxReader(f)
	idx := 0
	for {
		msgReader, fromDate, err := mr.NextMessage()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read mbox %q message #%d: %w", absPath, idx+1, err)
		}
		idx++
		if err := fn(idx, msgReader, fromDate); err != nil {
			return err
		}
	}
}

func stageAndParse(dryRun bool, storageMgr *storage.Manager, raw io.Reader) (*storage.TempWriteResult, *mimeparse.ParsedMessage, func(), error) {
	if dryRun {
		h := sha256.New()
		cr := &countingReader{r: io.TeeReader(raw, h)}
		parsed := mimeparse.Parse(cr)
		// Drain any remaining bytes so SHA-256 and exact byte count cover the entire raw message.
		if _, err := io.Copy(io.Discard, cr); err != nil {
			return nil, nil, func() {}, err
		}
		staged := &storage.TempWriteResult{
			SHA256: hex.EncodeToString(h.Sum(nil)),
			Size:   cr.n,
		}
		return staged, parsed, func() {}, nil
	}

	staged, err := storageMgr.WriteTemp(raw)
	if err != nil {
		return nil, nil, func() {}, err
	}
	cleanup := func() {
		_ = storageMgr.DiscardTemp(staged.TmpPath)
	}
	f, err := os.Open(staged.TmpPath)
	if err != nil {
		cleanup()
		return nil, nil, func() {}, err
	}
	parsed := mimeparse.Parse(f)
	_ = f.Close()
	return staged, parsed, cleanup, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func resolveDate(parsed *mimeparse.ParsedMessage, fromDate time.Time, filePath string) time.Time {
	if parsed != nil && parsed.HasDate && !parsed.DateUTC.IsZero() {
		return parsed.DateUTC.UTC()
	}
	if !fromDate.IsZero() {
		return fromDate.UTC()
	}
	if fi, err := os.Stat(filePath); err == nil {
		return fi.ModTime().UTC()
	}
	return time.Unix(0, 0).UTC()
}

func skeletonForAccount(name string) *db.Account {
	return &db.Account{
		Name:             name,
		ProviderType:     "generic",
		AuthType:         "none",
		Sensitivity:      db.SensitivityWork,
		ArchiveTrigger:   db.ArchiveTriggerManual,
		RemoteRemoveMode: db.RemoteRemoveModeExpunge,
	}
}

func persistHistoricalMessage(
	ctx context.Context,
	store *db.Store,
	storageMgr *storage.Manager,
	account *db.Account,
	category storage.ArchiveCategory,
	isSent bool,
	dateUTC time.Time,
	staged *storage.TempWriteResult,
	parsed *mimeparse.ParsedMessage,
) (*db.Message, error) {
	archiveRelPath, err := storageMgr.CommitArchive(staged.TmpPath, account.Name, category, dateUTC, staged.SHA256)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	removedAt := now
	msg := &db.Message{
		ID:              "msg_" + uuid.NewString(),
		AccountID:       account.ID,
		MessageIDHeader: parsed.MessageID,
		ThreadID:        resolveImportedThreadID(ctx, store.DB(), account.ID, parsed),
		InReplyTo:       parsed.InReplyTo,
		ReferencesJSON:  mimeparse.FormatStringsJSON(parsed.References),
		DeliveredTo:     parsed.DeliveredTo,
		FromJSON:        mimeparse.FormatAddressesJSON(parsed.From),
		FromText:        parsed.FromText,
		ToJSON:          mimeparse.FormatAddressesJSON(parsed.To),
		ToText:          parsed.ToText,
		CCJSON:          mimeparse.FormatAddressesJSON(parsed.CC),
		BCCJSON:         mimeparse.FormatAddressesJSON(parsed.BCC),
		Subject:         parsed.Subject,
		Snippet:         parsed.Snippet,
		TextBody:        parsed.TextBody,
		TextBodyDerived: parsed.TextBodyDerivedFromHTML,
		HTMLBody:        "", // Migration v11: HTML is rendered on demand from immutable .eml.
		DateUTC:         dateUTC,
		ReceivedAt:      dateUTC,
		IsSent:          isSent,
		IsRead:          true,
		ArchiveRelPath:  archiveRelPath,
		ContentSHA256:   staged.SHA256,
		RawSize:         staged.Size,
		ParseWarning:    parsed.ParseWarning,
		State:           db.StateRemoteRemoved,
		InboxActive:     false,
		RemoteRemovedAt: &removedAt,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	atts := make([]*db.Attachment, 0, len(parsed.Attachments))
	for _, a := range parsed.Attachments {
		atts = append(atts, &db.Attachment{
			PartID:        a.PartID,
			Filename:      a.Filename,
			ContentType:   a.ContentType,
			Size:          a.Size,
			ContentID:     a.ContentID,
			IsInline:      a.IsInline,
			ContentSHA256: a.SHA256,
		})
	}

	err = store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := db.InsertMessage(ctx, tx, msg); err != nil {
			return err
		}
		if len(atts) > 0 {
			if err := db.InsertAttachments(ctx, tx, msg.ID, atts); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return msg, nil
}

func resolveImportedThreadID(ctx context.Context, q db.DBTX, accountID string, parsed *mimeparse.ParsedMessage) string {
	if parsed.InReplyTo != "" {
		if m, err := db.FindMessageByMessageIDHeader(ctx, q, accountID, parsed.InReplyTo); err == nil && m.ThreadID != "" {
			return m.ThreadID
		}
	}
	for i := len(parsed.References) - 1; i >= 0; i-- {
		if m, err := db.FindMessageByMessageIDHeader(ctx, q, accountID, parsed.References[i]); err == nil && m.ThreadID != "" {
			return m.ThreadID
		}
	}
	return "thr_" + uuid.NewString()
}

func findArchivedBySHA256(ctx context.Context, q db.DBTX, preferredAccName, sha256Hex string) (*db.Message, error) {
	if preferredAccName != "" {
		if acc, err := db.GetAccountByName(ctx, q, preferredAccName); err == nil {
			if m, err := db.FindMessageByAccountSHA256(ctx, q, acc.ID, sha256Hex); err == nil {
				return m, nil
			} else if !errors.Is(err, db.ErrNotFound) {
				return nil, err
			}
		} else if !errors.Is(err, db.ErrNotFound) {
			return nil, err
		}
	}
	if m, err := db.FindMessageBySHA256(ctx, q, sha256Hex); err == nil {
		return m, nil
	} else if !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}
	return nil, nil
}

func isDupInDryOrDB(
	ctx context.Context,
	store *db.Store,
	acc *db.Account,
	accName, sha256Hex string,
	dryByAccountSHA map[string]string,
) bool {
	if _, ok := dryByAccountSHA[accName+"|"+sha256Hex]; ok {
		return true
	}
	if store != nil && !strings.HasPrefix(acc.ID, "dry_acc_") {
		if _, err := db.FindMessageByAccountSHA256(ctx, store.DB(), acc.ID, sha256Hex); err == nil {
			return true
		}
	}
	return false
}

func lookupBySHA256DryOrDB(
	ctx context.Context,
	store *db.Store,
	preferredAccName, sha256Hex string,
	dryByAccountSHA, dryByGlobalSHA map[string]string,
) (string, *db.Message) {
	if preferredAccName != "" {
		if k, ok := dryByAccountSHA[preferredAccName+"|"+sha256Hex]; ok {
			return k, nil
		}
	}
	if k, ok := dryByGlobalSHA[sha256Hex]; ok {
		return k, nil
	}
	if store != nil {
		if m, err := findArchivedBySHA256(ctx, store.DB(), preferredAccName, sha256Hex); err == nil && m != nil {
			return m.ID, m
		}
	}
	return "", nil
}
