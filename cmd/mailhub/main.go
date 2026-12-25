package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/nil-err/letterroost/internal/importer"
)

var (
	version = "dev"
	commit  = "none"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "mailhub %s (commit=%s, go=%s, %s/%s) LetterRoost\n",
			version, commit, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return 0

	case "help", "--help", "-h":
		printUsage(stdout)
		return 0

	case "import-mbox":
		return runImportMbox(args[1:], stdout, stderr)

	case "hash-password":
		return runHashPassword(args[1:], os.Stdin, stdout, stderr)

	case "serve":
		return runServe(args[1:], stdout, stderr)

	case "check-master-key":
		return runCheckMasterKey(args[1:], stdout, stderr)

	case "backup-db":
		return runBackupDB(args[1:], stdout, stderr)

	case "revoke-sessions":
		return runRevokeSessions(args[1:], stdout, stderr)

	case "healthcheck":
		return runHealthcheck(args[1:], stdout, stderr)

	case "rebuild-collections":
		return runRebuildCollections(args[1:], stdout, stderr)

	case "reparse-dates":
		return runReparseDates(args[1:], stdout, stderr)

	case "reindex-fts":
		return runReindexFTS(args[1:], stdout, stderr)

	default:
		fmt.Fprintf(stderr, "unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "LetterRoost（信巢）")
	fmt.Fprintln(w, "Usage: mailhub <command> [flags]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  serve                Start LetterRoost HTTP server, embedded Web UI, and IMAP sync engine")
	fmt.Fprintln(w, "  hash-password        Generate an Argon2id PHC password hash for MAILHUB_ADMIN_PASSWORD_HASH")
	fmt.Fprintln(w, "  import-mbox          Import Thunderbird Local Folders mbox tree losslessly")
	fmt.Fprintln(w, "  check-master-key     Verify MAILHUB_MASTER_KEY against an offline snapshot (--data-dir DIR)")
	fmt.Fprintln(w, "  backup-db            Create an atomic, integrity-verified SQLite VACUUM INTO snapshot")
	fmt.Fprintln(w, "  revoke-sessions      Invalidate all Web and iOS sessions in an offline snapshot (--data-dir DIR)")
	fmt.Fprintln(w, "  healthcheck          Probe LetterRoost /health endpoint (zero-dependency Docker HEALTHCHECK)")
	fmt.Fprintln(w, "  rebuild-collections  Verify archive SHA-256 and rebuild collections/ hard links from SQLite")
	fmt.Fprintln(w, "  reparse-dates        Re-parse unparseable Date headers from verified archive .eml files")
	fmt.Fprintln(w, "  reindex-fts          Backfill searchable plain text for HTML-only archive .eml files and rebuild FTS5")
	fmt.Fprintln(w, "  version              Print LetterRoost version and build info")
}

func runImportMbox(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("import-mbox", flag.ContinueOnError)
	fs.SetOutput(stderr)

	opts := importer.Options{AccountRoots: map[string]string{}, FolderOwners: map[string]string{}}
	mapping := func(dest map[string]string) func(string) error {
		return func(value string) error {
			root, account, ok := strings.Cut(value, "=")
			if _, exists := dest[root]; !ok || exists {
				return fmt.Errorf("expected unique ROOT=ACCOUNT mapping")
			}
			dest[root] = account
			return nil
		}
	}
	fs.Func("account-root", "Logical Thunderbird ROOT=ACCOUNT (repeatable, omit .sbd)", mapping(opts.AccountRoots))
	fs.Func("folder-owner", "Collection ROOT=ACCOUNT for unmatched messages (repeatable)", mapping(opts.FolderOwners))
	fs.StringVar(&opts.LegacyRoot, "legacy-root", "", "Legacy root containing mapped account directories")
	fs.BoolVar(&opts.CollectionsOnly, "collections-only", false, "Explicitly treat every root as a collection")
	fs.StringVar(&opts.SourceDir, "source", "", "Path to Thunderbird Local Folders directory (required)")
	fs.StringVar(&opts.DataDir, "data-dir", "", "Path to LetterRoost data directory (required)")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "Analyze and generate report without modifying data-dir")
	fs.StringVar(&opts.ReportJSON, "report-json", "", "Optional output path for JSON verification report")
	fs.StringVar(&opts.ReportMD, "report-md", "", "Optional output path for Markdown verification report")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if opts.SourceDir == "" || opts.DataDir == "" {
		fmt.Fprintln(stderr, "error: --source and --data-dir are required")
		fs.Usage()
		return 2
	}

	report, err := importer.Run(context.Background(), opts)
	if err != nil {
		fmt.Fprintf(stderr, "import-mbox failed: %v\n", err)
		return 1
	}

	mode := "LIVE"
	if report.DryRun {
		mode = "DRY-RUN"
	}
	fmt.Fprintf(stdout, "mailhub import-mbox [%s] completed: source=%d newly_archived=%d cross_folder_linked=%d duplicates_skipped=%d orphan_backfilled=%d parse_warnings=%d verified=%v\n",
		mode,
		report.SourceMessages,
		report.NewlyArchived,
		report.CrossFolderLinked,
		report.DuplicatesSkipped,
		report.OrphanBackfilled,
		report.ParseWarnings,
		report.Verified,
	)
	if !report.Verified {
		fmt.Fprintln(stderr, "error: verification count invariant failed")
		return 1
	}
	return 0
}
