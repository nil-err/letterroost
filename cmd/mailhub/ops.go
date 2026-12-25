package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/storage"
)

const (
	defaultHealthcheckURL     = "http://127.0.0.1:8080/health"
	defaultHealthcheckTimeout = 3 * time.Second
)

func runBackupDB(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("backup-db", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dataDir := strings.TrimSpace(os.Getenv("MAILHUB_DATA_DIR"))
	outDir := strings.TrimSpace(os.Getenv("MAILHUB_BACKUP_DIR"))
	var outputPath string
	var overwrite bool
	keep := db.DefaultSnapshotKeep
	if rawKeep := strings.TrimSpace(os.Getenv("MAILHUB_BACKUP_KEEP")); rawKeep != "" {
		parsedKeep, err := strconv.Atoi(rawKeep)
		if err != nil {
			fmt.Fprintf(stderr, "error: invalid MAILHUB_BACKUP_KEEP=%q (must be integer >= 1)\n", rawKeep)
			return 2
		}
		keep = parsedKeep
	}

	fs.StringVar(&dataDir, "data-dir", dataDir, "Path to LetterRoost data directory (env MAILHUB_DATA_DIR)")
	fs.StringVar(&outputPath, "output", "", "Optional explicit output file path for the SQLite snapshot")
	fs.StringVar(&outDir, "out-dir", outDir, "Optional directory for managed rotating snapshots (env MAILHUB_BACKUP_DIR; default <data-dir>/db/snapshots)")
	fs.BoolVar(&overwrite, "overwrite", false, "Allow replacing an existing regular file specified by --output")
	fs.IntVar(&keep, "keep", keep, "Number of recent managed snapshots to retain (env MAILHUB_BACKUP_KEEP; default 3, supports >= 1)")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "error: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}
	var outputFlagSet, outDirFlagSet bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "output" {
			outputFlagSet = true
		}
		if f.Name == "out-dir" {
			outDirFlagSet = true
		}
	})
	if outputFlagSet && outDirFlagSet {
		fmt.Fprintln(stderr, "error: --output and --out-dir are mutually exclusive")
		return 2
	}
	if outputFlagSet && !outDirFlagSet {
		outDir = ""
	}
	if strings.TrimSpace(dataDir) == "" {
		fmt.Fprintln(stderr, "error: --data-dir (or MAILHUB_DATA_DIR) is required")
		fs.Usage()
		return 2
	}
	if keep < 1 {
		fmt.Fprintf(stderr, "error: --keep (or MAILHUB_BACKUP_KEEP) must be >= 1 (got %d)\n", keep)
		return 2
	}

	if overwrite && strings.TrimSpace(outputPath) == "" {
		fmt.Fprintln(stderr, "error: --overwrite requires --output")
		return 2
	}

	res, err := db.BackupDatabase(context.Background(), db.BackupOptions{
		DataDir:    dataDir,
		OutputPath: outputPath,
		OutputDir:  outDir,
		Overwrite:  overwrite,
		Keep:       keep,
	})
	if err != nil {
		fmt.Fprintf(stderr, "backup-db failed: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "mailhub backup-db completed: snapshot=%s size_bytes=%d pruned=%d integrity=ok\n",
		res.SnapshotPath, res.SizeBytes, len(res.PrunedPaths))
	return 0
}

func runHealthcheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	fs.SetOutput(stderr)

	targetURL := defaultHealthcheckURL
	timeout := defaultHealthcheckTimeout

	fs.StringVar(&targetURL, "url", targetURL, "Healthcheck endpoint URL")
	fs.DurationVar(&timeout, "timeout", timeout, "HTTP probe timeout")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "error: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}
	if timeout <= 0 {
		fmt.Fprintf(stderr, "error: --timeout must be > 0 (got %s)\n", timeout)
		return 2
	}

	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		fmt.Fprintf(stderr, "error: invalid --url %q (must be http:// or https://)\n", targetURL)
		return 2
	}

	if err := probeHealth(context.Background(), u.String(), timeout); err != nil {
		fmt.Fprintf(stderr, "healthcheck failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "mailhub healthcheck ok (url=%s)\n", u.String())
	return 0
}

func probeHealth(ctx context.Context, targetURL string, timeout time.Duration) error {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	// Bypass environment HTTP(S)_PROXY so localhost container healthchecks never route via external proxies.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", targetURL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return fmt.Errorf("read health response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected HTTP status %d (body=%q)", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var payload struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("decode health JSON: %w", err)
	}
	if payload.Status != "ok" {
		return fmt.Errorf("unhealthy status %q (expected \"ok\")", payload.Status)
	}
	return nil
}

type rebuildCollectionsReport struct {
	DryRun             bool
	TotalItems         int
	VerifiedArchives   int
	AllArchivesChecked int
	Created            int
	Existing           int
	Failures           []string
}

func runRebuildCollections(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rebuild-collections", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dataDir := strings.TrimSpace(os.Getenv("MAILHUB_DATA_DIR"))
	var dryRun bool
	var verifyAllArchives bool

	fs.StringVar(&dataDir, "data-dir", dataDir, "Path to LetterRoost data directory (env MAILHUB_DATA_DIR)")
	fs.BoolVar(&dryRun, "dry-run", false, "Verify archive SHA-256 and plan links without modifying disk")
	fs.BoolVar(&verifyAllArchives, "verify-all-archives", false, "Also verify SHA-256 and size for every archived message in messages table")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "error: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}
	if strings.TrimSpace(dataDir) == "" {
		fmt.Fprintln(stderr, "error: --data-dir (or MAILHUB_DATA_DIR) is required")
		fs.Usage()
		return 2
	}

	report, err := rebuildCollections(context.Background(), dataDir, dryRun, verifyAllArchives)
	if err != nil {
		fmt.Fprintf(stderr, "rebuild-collections failed: %v\n", err)
		return 1
	}

	mode := "LIVE"
	if report.DryRun {
		mode = "DRY-RUN"
	}
	if verifyAllArchives {
		fmt.Fprintf(stdout, "mailhub rebuild-collections [%s] completed: total_items=%d verified_archives=%d all_archives_checked=%d created=%d existing=%d failed=%d\n",
			mode, report.TotalItems, report.VerifiedArchives, report.AllArchivesChecked, report.Created, report.Existing, len(report.Failures))
	} else {
		fmt.Fprintf(stdout, "mailhub rebuild-collections [%s] completed: total_items=%d verified_archives=%d created=%d existing=%d failed=%d\n",
			mode, report.TotalItems, report.VerifiedArchives, report.Created, report.Existing, len(report.Failures))
	}

	if len(report.Failures) > 0 {
		for _, msg := range report.Failures {
			fmt.Fprintf(stderr, "  ERROR: %s\n", msg)
		}
		return 1
	}
	return 0
}

func rebuildCollections(ctx context.Context, dataDir string, dryRun, verifyAllArchives bool) (*rebuildCollectionsReport, error) {
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data-dir: %w", err)
	}
	dbPath := filepath.Join(absData, "db", "mailhub.sqlite")
	store, err := db.OpenReadOnly(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite read-only: %w", err)
	}
	defer store.Close()

	if err := db.CheckIntegrity(ctx, store.DB()); err != nil {
		return nil, err
	}

	items, err := db.ListCollectionRebuildItems(ctx, store.DB())
	if err != nil {
		return nil, err
	}

	var inspector *storage.ReadOnlyInspector
	var mgr *storage.Manager
	var verifyArchiveFn func(relPath, expectedSHA256 string, expectedSize int64) error

	if dryRun {
		inspector, err = storage.NewReadOnlyInspector(absData)
		if err != nil {
			return nil, fmt.Errorf("open read-only storage inspector: %w", err)
		}
		defer inspector.Close()
		verifyArchiveFn = inspector.VerifyArchive
	} else {
		mgr, err = storage.NewManager(absData)
		if err != nil {
			return nil, fmt.Errorf("init storage manager: %w", err)
		}
		defer mgr.Close()
		verifyArchiveFn = mgr.VerifyArchive
	}

	report := &rebuildCollectionsReport{
		DryRun:     dryRun,
		TotalItems: len(items),
	}

	verifiedPaths := make(map[string]error)
	verifyOnce := func(relPath, sha string, size int64) error {
		key := fmt.Sprintf("%s|%s|%d", relPath, sha, size)
		if prevErr, seen := verifiedPaths[key]; seen {
			return prevErr
		}
		verr := verifyArchiveFn(relPath, sha, size)
		verifiedPaths[key] = verr
		return verr
	}

	for _, item := range items {
		cleanFP, err := db.CleanFolderPath(item.FolderPath)
		if err != nil {
			report.Failures = append(report.Failures, fmt.Sprintf("message=%s folder=%q invalid folder path: %v", item.MessageID, item.FolderPath, err))
			continue
		}

		if err := verifyOnce(item.ArchiveRelPath, item.ContentSHA256, item.RawSize); err != nil {
			report.Failures = append(report.Failures, fmt.Sprintf("message=%s archive=%q verification failed: %v", item.MessageID, item.ArchiveRelPath, err))
			continue
		}
		report.VerifiedArchives++

		linkName, err := resolveRebuildLinkFilename(item, cleanFP)
		if err != nil {
			report.Failures = append(report.Failures, fmt.Sprintf("message=%s folder=%q invalid collection_rel_path %q: %v", item.MessageID, cleanFP, item.CollectionRelPath, err))
			continue
		}

		if dryRun {
			exists, _, err := inspector.InspectCollectionLink(item.ArchiveRelPath, cleanFP, linkName)
			if err != nil {
				report.Failures = append(report.Failures, fmt.Sprintf("message=%s folder=%q inspect collection link failed: %v", item.MessageID, cleanFP, err))
				continue
			}
			if exists {
				report.Existing++
			} else {
				report.Created++
			}
			continue
		}

		existed, err := mgr.HasCollectionLink(cleanFP, linkName)
		if err != nil {
			report.Failures = append(report.Failures, fmt.Sprintf("message=%s folder=%q check existing link failed: %v", item.MessageID, cleanFP, err))
			continue
		}
		if _, err := mgr.EnsureCollectionLink(item.ArchiveRelPath, cleanFP, linkName); err != nil {
			report.Failures = append(report.Failures, fmt.Sprintf("message=%s folder=%q rebuild link failed: %v", item.MessageID, cleanFP, err))
			continue
		}
		if existed {
			report.Existing++
		} else {
			report.Created++
		}
	}

	if verifyAllArchives {
		allMsgs, err := db.ListAllArchiveVerifyItems(ctx, store.DB())
		if err != nil {
			return nil, err
		}
		for _, m := range allMsgs {
			report.AllArchivesChecked++
			if err := verifyOnce(m.ArchiveRelPath, m.ContentSHA256, m.RawSize); err != nil {
				report.Failures = append(report.Failures, fmt.Sprintf("archive-audit message=%s archive=%q failed: %v", m.MessageID, m.ArchiveRelPath, err))
			}
		}
	}

	return report, nil
}

func resolveRebuildLinkFilename(item db.CollectionRebuildItem, cleanFolderPath string) (string, error) {
	raw := strings.TrimSpace(item.CollectionRelPath)
	if raw != "" {
		if strings.ContainsRune(raw, 0) || strings.Contains(raw, `\`) || strings.HasPrefix(raw, "/") || filepath.IsAbs(raw) {
			return "", errors.New("unsafe collection_rel_path")
		}
		parts := strings.Split(raw, "/")
		if len(parts) < 3 || parts[0] != "collections" {
			return "", errors.New("collection_rel_path must stay inside collections/")
		}
		for _, seg := range parts[1:] {
			if seg == "" || seg == "." || seg == ".." {
				return "", errors.New("path traversal segment in collection_rel_path")
			}
		}
		dir := path.Join(parts[1 : len(parts)-1]...)
		if dir == cleanFolderPath {
			return parts[len(parts)-1], nil
		}
	}
	return storage.CollectionLinkFilename(item.AccountName, item.MessageID, item.ArchiveRelPath), nil
}

type dateReparseChange struct {
	MessageID  string
	OldDate    string
	NewDate    string
	NewDateUTC time.Time
	OldWarning string
	NewWarning string
}

type reparseDatesReport struct {
	DryRun     bool
	Candidates int
	Updated    int
	Unchanged  int
	Changes    []dateReparseChange
	Failures   []string
}

func runReparseDates(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reparse-dates", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dataDir := strings.TrimSpace(os.Getenv("MAILHUB_DATA_DIR"))
	var dryRun bool

	fs.StringVar(&dataDir, "data-dir", dataDir, "Path to LetterRoost data directory (env MAILHUB_DATA_DIR)")
	fs.BoolVar(&dryRun, "dry-run", false, "Verify archive .eml files and preview date repairs without modifying SQLite")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "error: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}
	if strings.TrimSpace(dataDir) == "" {
		fmt.Fprintln(stderr, "error: --data-dir (or MAILHUB_DATA_DIR) is required")
		fs.Usage()
		return 2
	}

	report, err := reparseDates(context.Background(), dataDir, dryRun)
	if err != nil {
		fmt.Fprintf(stderr, "reparse-dates failed: %v\n", err)
		return 1
	}

	if report.DryRun {
		for _, ch := range report.Changes {
			fmt.Fprintf(stdout, "  [DRY-RUN] id=%s date=%s -> %s warning=%q -> %q\n",
				ch.MessageID, ch.OldDate, ch.NewDate, ch.OldWarning, ch.NewWarning)
		}
	}

	mode := "LIVE"
	if report.DryRun {
		mode = "DRY-RUN"
	}
	fmt.Fprintf(stdout, "mailhub reparse-dates [%s] completed: candidates=%d updated=%d unchanged=%d failed=%d\n",
		mode, report.Candidates, report.Updated, report.Unchanged, len(report.Failures))

	if len(report.Failures) > 0 {
		for _, msg := range report.Failures {
			fmt.Fprintf(stderr, "  ERROR: %s\n", msg)
		}
		return 1
	}
	return 0
}

func resolveExistingSQLiteDB(absDataDir string) (string, error) {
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
		return "", errors.New("db path must be a regular directory")
	}
	dbRoot, err := dataRoot.OpenRoot("db")
	if err != nil {
		return "", fmt.Errorf("open db dir root: %w", err)
	}
	defer dbRoot.Close()

	fileFI, err := dbRoot.Lstat("mailhub.sqlite")
	if err != nil {
		return "", fmt.Errorf("stat sqlite db: %w", err)
	}
	if fileFI.Mode()&os.ModeSymlink != 0 || !fileFI.Mode().IsRegular() {
		return "", errors.New("db/mailhub.sqlite must be a regular file")
	}
	return filepath.Join(absDataDir, "db", "mailhub.sqlite"), nil
}

func reparseDates(ctx context.Context, dataDir string, dryRun bool) (*reparseDatesReport, error) {
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data-dir: %w", err)
	}
	dbPath, err := resolveExistingSQLiteDB(absData)
	if err != nil {
		return nil, err
	}

	var store *db.Store
	if dryRun {
		store, err = db.OpenReadOnly(ctx, dbPath)
		if err != nil {
			return nil, fmt.Errorf("open sqlite read-only: %w", err)
		}
	} else {
		store, err = db.Open(ctx, dbPath)
		if err != nil {
			return nil, fmt.Errorf("open sqlite: %w", err)
		}
	}
	defer store.Close()

	if err := db.CheckIntegrity(ctx, store.DB()); err != nil {
		return nil, err
	}

	inspector, err := storage.NewReadOnlyInspector(absData)
	if err != nil {
		return nil, fmt.Errorf("open read-only storage inspector: %w", err)
	}
	defer inspector.Close()

	candidates, err := db.ListDateReparseCandidates(ctx, store.DB())
	if err != nil {
		return nil, err
	}

	report := &reparseDatesReport{
		DryRun:     dryRun,
		Candidates: len(candidates),
	}

	var planned []dateReparseChange
	for _, cand := range candidates {
		f, err := inspector.OpenVerifiedArchive(cand.ArchiveRelPath, cand.ContentSHA256, cand.RawSize)
		if err != nil {
			report.Failures = append(report.Failures,
				fmt.Sprintf("message=%s archive=%q verification failed: %v", cand.ID, cand.ArchiveRelPath, err))
			continue
		}
		parsed := mimeparse.Parse(f)
		_ = f.Close()

		if !parsed.HasDate {
			report.Unchanged++
			continue
		}
		newDateRaw := db.FormatTime(parsed.DateUTC)
		newWarning := parsed.ParseWarning
		if newDateRaw == cand.DateUTCRaw && newWarning == cand.ParseWarning {
			report.Unchanged++
			continue
		}
		planned = append(planned, dateReparseChange{
			MessageID:  cand.ID,
			OldDate:    cand.DateUTCRaw,
			NewDate:    newDateRaw,
			NewDateUTC: parsed.DateUTC,
			OldWarning: cand.ParseWarning,
			NewWarning: newWarning,
		})
	}

	report.Changes = planned
	if dryRun {
		report.Updated = len(planned)
		return report, nil
	}

	if len(planned) > 0 {
		now := time.Now().UTC()
		err := store.WithTx(ctx, func(tx *sql.Tx) error {
			for _, ch := range planned {
				if err := db.UpdateMessageDateAndWarning(ctx, tx, ch.MessageID, ch.NewDateUTC, ch.NewWarning, now); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		report.Updated = len(planned)
	}
	return report, nil
}

type ftsBackfillPlan struct {
	MessageID       string
	TextBody        string
	TextBodyDerived bool
	Snippet         string
}

type reindexFTSReport struct {
	DryRun     bool
	Candidates int
	Updated    int
	Unchanged  int
	FTSRebuilt bool
	Failures   []string
}

func runReindexFTS(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reindex-fts", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dataDir := strings.TrimSpace(os.Getenv("MAILHUB_DATA_DIR"))
	var dryRun bool

	fs.StringVar(&dataDir, "data-dir", dataDir, "Path to LetterRoost data directory (env MAILHUB_DATA_DIR)")
	fs.BoolVar(&dryRun, "dry-run", false, "Verify archive .eml files and preview HTML-only backfill count without modifying SQLite")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "error: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}
	if strings.TrimSpace(dataDir) == "" {
		fmt.Fprintln(stderr, "error: --data-dir (or MAILHUB_DATA_DIR) is required")
		fs.Usage()
		return 2
	}

	report, err := reindexFTS(context.Background(), dataDir, dryRun)
	if err != nil {
		fmt.Fprintf(stderr, "reindex-fts failed: %v\n", err)
		return 1
	}

	mode := "LIVE"
	if report.DryRun {
		mode = "DRY-RUN"
	}
	fmt.Fprintf(stdout, "mailhub reindex-fts [%s] completed: candidates=%d updated=%d unchanged=%d fts_rebuilt=%v failed=%d\n",
		mode, report.Candidates, report.Updated, report.Unchanged, report.FTSRebuilt, len(report.Failures))

	if len(report.Failures) > 0 {
		for _, msg := range report.Failures {
			fmt.Fprintf(stderr, "  ERROR: %s\n", msg)
		}
		return 1
	}
	return 0
}

func reindexFTS(ctx context.Context, dataDir string, dryRun bool) (*reindexFTSReport, error) {
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data-dir: %w", err)
	}
	dbPath, err := resolveExistingSQLiteDB(absData)
	if err != nil {
		return nil, err
	}

	var store *db.Store
	if dryRun {
		store, err = db.OpenReadOnly(ctx, dbPath)
		if err != nil {
			return nil, fmt.Errorf("open sqlite read-only: %w", err)
		}
	} else {
		store, err = db.Open(ctx, dbPath)
		if err != nil {
			return nil, fmt.Errorf("open sqlite: %w", err)
		}
	}
	defer store.Close()

	if err := db.CheckIntegrity(ctx, store.DB()); err != nil {
		return nil, err
	}

	inspector, err := storage.NewReadOnlyInspector(absData)
	if err != nil {
		return nil, fmt.Errorf("open read-only storage inspector: %w", err)
	}
	defer inspector.Close()

	candidates, err := db.ListHTMLOnlyBackfillCandidates(ctx, store.DB())
	if err != nil {
		return nil, err
	}

	report := &reindexFTSReport{
		DryRun:     dryRun,
		Candidates: len(candidates),
	}

	var planned []ftsBackfillPlan
	for _, cand := range candidates {
		f, err := inspector.OpenVerifiedArchive(cand.ArchiveRelPath, cand.ContentSHA256, cand.RawSize)
		if err != nil {
			report.Failures = append(report.Failures,
				fmt.Sprintf("message=%s archive=%q verification failed: %v", cand.ID, cand.ArchiveRelPath, err))
			continue
		}
		parsed := mimeparse.Parse(f)
		_ = f.Close()

		textBody := strings.TrimSpace(parsed.TextBody)
		if textBody == "" {
			report.Unchanged++
			continue
		}
		planned = append(planned, ftsBackfillPlan{
			MessageID:       cand.ID,
			TextBody:        textBody,
			TextBodyDerived: parsed.TextBodyDerivedFromHTML,
			Snippet:         parsed.Snippet,
		})
	}

	if dryRun {
		report.Updated = len(planned)
		return report, nil
	}

	const batchSize = 100
	now := time.Now().UTC()
	for start := 0; start < len(planned); start += batchSize {
		end := start + batchSize
		if end > len(planned) {
			end = len(planned)
		}
		batch := planned[start:end]
		err := store.WithTx(ctx, func(tx *sql.Tx) error {
			for _, item := range batch {
				if err := db.UpdateMessageTextBodyAndSnippet(ctx, tx, item.MessageID, item.TextBody, item.Snippet, item.TextBodyDerived, now); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		report.Updated += len(batch)
	}

	if err := db.RebuildMessagesFTS(ctx, store.DB()); err != nil {
		return nil, err
	}
	report.FTSRebuilt = true

	// Best-effort WAL truncation after FTS rebuild to keep -wal compact.
	_, _ = store.CheckpointTruncate(ctx)
	return report, nil
}
