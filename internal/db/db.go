package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// DefaultJournalSizeLimitBytes caps SQLite WAL file retention to 16 MiB after checkpoints.
const DefaultJournalSizeLimitBytes = 16 * 1024 * 1024

// WALCheckpointResult holds the outcome of SQLite PRAGMA wal_checkpoint(TRUNCATE).
type WALCheckpointResult struct {
	Busy               int
	LogFrames          int
	CheckpointedFrames int
}

// ErrNotFound is returned when a requested database record does not exist.
var ErrNotFound = errors.New("record not found")

// ErrIncompatibleSchema is returned by OpenReadOnly when an existing SQLite file
// does not match the required LetterRoost schema.
var ErrIncompatibleSchema = errors.New("sqlite schema is missing or incompatible")

// DBTX abstracts *sql.DB and *sql.Tx so repository functions work seamlessly inside or outside transactions.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Store wraps a SQLite database configured with WAL, foreign keys, and versioned migrations.
type Store struct {
	db       *sql.DB
	path     string
	memory   bool
	readOnly bool
}

// Open opens (or creates) a SQLite database at path, applies required PRAGMAs, and runs idempotent migrations.
// Pass ":memory:" for an ephemeral in-memory database (primarily for tests).
func Open(ctx context.Context, path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("sqlite path must not be empty")
	}

	isMemory := path == ":memory:" || strings.HasPrefix(path, "file::memory:")
	var dsn string
	if isMemory {
		dsn = ":memory:"
	} else {
		absPath, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolve sqlite path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(absPath), 0o750); err != nil {
			return nil, fmt.Errorf("create sqlite dir: %w", err)
		}
		u := &url.URL{
			Scheme: "file",
			Path:   filepath.ToSlash(absPath),
		}
		q := url.Values{}
		q.Add("_pragma", "foreign_keys(ON)")
		q.Add("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "synchronous(NORMAL)")
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", fmt.Sprintf("journal_size_limit(%d)", DefaultJournalSizeLimitBytes))
		u.RawQuery = q.Encode()
		dsn = u.String()
		path = absPath
	}

	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Serialize access within this process to eliminate intra-process SQLITE_BUSY contention
	// while retaining WAL mode for safe concurrent external snapshots (sqlite3 .backup).
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)

	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	pragmas := []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
		"PRAGMA synchronous = NORMAL",
	}
	if !isMemory {
		pragmas = append([]string{
			"PRAGMA journal_mode = WAL",
			fmt.Sprintf("PRAGMA journal_size_limit = %d", DefaultJournalSizeLimitBytes),
		}, pragmas...)
	}
	for _, p := range pragmas {
		if _, err := sqlDB.ExecContext(ctx, p); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("apply %q: %w", p, err)
		}
	}

	s := &Store{
		db:     sqlDB,
		path:   path,
		memory: isMemory,
	}
	if err := s.Migrate(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return s, nil
}

// OpenReadOnly opens an existing SQLite database strictly in read-only mode (mode=ro&immutable=0,
// query_only=ON) without altering journal_mode, creating WAL files, or running migrations.
// It validates schema compatibility and returns ErrIncompatibleSchema if the existing database
// does not contain the expected LetterRoost tables and migration level.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	// Migration 8+ adds indexes/columns or cleans up legacy tables. Existing v7+ snapshots remain readable.
	return openReadOnly(ctx, path, 7)
}

func openReadOnly(ctx context.Context, path string, minVersion int) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("sqlite path must not be empty")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve sqlite path: %w", err)
	}
	fi, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("stat sqlite db %q: %w", absPath, err)
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("sqlite path %q is a directory", absPath)
	}

	u := &url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(absPath),
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("immutable", "0")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "query_only(ON)")
	u.RawQuery = q.Encode()

	sqlDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite read-only: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)

	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping sqlite read-only: %w", err)
	}
	if _, err := sqlDB.ExecContext(ctx, "PRAGMA query_only = ON"); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("enable query_only: %w", err)
	}

	s := &Store{
		db:       sqlDB,
		path:     absPath,
		readOnly: true,
	}
	if err := s.verifyReadOnlySchema(ctx, minVersion); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) verifyReadOnlySchema(ctx context.Context, minVersion int) error {
	var tbl string
	err := s.db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`,
	).Scan(&tbl)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: schema_migrations table not found", ErrIncompatibleSchema)
		}
		return fmt.Errorf("%w: query schema_migrations: %v", ErrIncompatibleSchema, err)
	}

	var maxVer sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxVer); err != nil {
		return fmt.Errorf("%w: read schema version: %v", ErrIncompatibleSchema, err)
	}
	wantVer := int64(minVersion)
	if !maxVer.Valid || maxVer.Int64 < wantVer {
		return fmt.Errorf("%w: db version=%d, required>=%d", ErrIncompatibleSchema, maxVer.Int64, wantVer)
	}

	for _, reqTable := range []string{"accounts", "messages", "folders", "folder_items"} {
		var name string
		err := s.db.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, reqTable,
		).Scan(&name)
		if err != nil {
			return fmt.Errorf("%w: required table %q missing", ErrIncompatibleSchema, reqTable)
		}
	}

	// Verify essential columns on messages exist (catches out-of-date v1 schema files).
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(messages)`)
	if err != nil {
		return fmt.Errorf("%w: inspect messages columns: %v", ErrIncompatibleSchema, err)
	}
	defer rows.Close()

	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return fmt.Errorf("%w: scan messages column info: %v", ErrIncompatibleSchema, err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%w: iterate messages columns: %v", ErrIncompatibleSchema, err)
	}
	for _, reqCol := range []string{"id", "account_id", "content_sha256", "archive_rel_path", "remote_remove_claim_token", "remote_remove_claimed_until"} {
		if !cols[reqCol] {
			return fmt.Errorf("%w: required messages column %q missing", ErrIncompatibleSchema, reqCol)
		}
	}
	return nil
}

// DB returns the underlying *sql.DB handle.
func (s *Store) DB() *sql.DB {
	return s.db
}

// Path returns the resolved database path.
func (s *Store) Path() string {
	return s.path
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// WithTx executes fn inside a SQLite transaction, rolling back on error or panic.
func (s *Store) WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() {
		if r := recover(); r != nil {
			_ = tx.Rollback()
			panic(r)
		}
	}()
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

// Migrate applies all unapplied versioned schema migrations idempotently.
func (s *Store) Migrate(ctx context.Context) error {
	if s.readOnly {
		return errors.New("cannot run migrations on a read-only store")
	}
	const createTableSQL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`
	if _, err := s.db.ExecContext(ctx, createTableSQL); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("query schema_migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan migration version: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate migration versions: %w", err)
	}
	_ = rows.Close()

	appliedV11 := false
	for _, m := range migrations {
		if applied[m.Version] {
			continue
		}
		err := s.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
				return fmt.Errorf("migration %d (%s): %w", m.Version, m.Name, err)
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`,
				m.Version, m.Name, FormatTime(time.Now()),
			)
			if err != nil {
				return fmt.Errorf("record migration %d (%s): %w", m.Version, m.Name, err)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if m.Version == 11 {
			appliedV11 = true
		}
	}
	if appliedV11 && !s.memory {
		// Best-effort bounded incremental vacuum + WAL truncate after v11 slimming so startup stays fast and safe.
		_, _ = s.db.ExecContext(ctx, `PRAGMA incremental_vacuum(2048)`)
		_, _ = s.CheckpointTruncate(ctx)
	}
	return nil
}

// AppliedMigrations lists all recorded schema migrations in ascending version order.
func (s *Store) AppliedMigrations(ctx context.Context) ([]MigrationRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT version, name, applied_at FROM schema_migrations ORDER BY version ASC`)
	if err != nil {
		return nil, fmt.Errorf("list migrations: %w", err)
	}
	defer rows.Close()

	var out []MigrationRecord
	for rows.Next() {
		var r MigrationRecord
		var ts string
		if err := rows.Scan(&r.Version, &r.Name, &ts); err != nil {
			return nil, fmt.Errorf("scan migration: %w", err)
		}
		t, err := ParseTime(ts)
		if err != nil {
			return nil, err
		}
		r.AppliedAt = t
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReadOnly reports whether the store was opened without migrations or writes.
func (s *Store) ReadOnly() bool { return s.readOnly }

// CheckpointTruncate runs PRAGMA wal_checkpoint(TRUNCATE) on a writable file-backed store
// to reclaim unbounded -wal disk usage after bulk writes or backups.
func (s *Store) CheckpointTruncate(ctx context.Context) (WALCheckpointResult, error) {
	var res WALCheckpointResult
	if s == nil || s.db == nil || s.memory || s.readOnly {
		return res, nil
	}
	if err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(
		&res.Busy, &res.LogFrames, &res.CheckpointedFrames,
	); err != nil {
		return res, fmt.Errorf("wal checkpoint truncate: %w", err)
	}
	return res, nil
}

// CheckpointTruncatePath opens a short-lived connection to sqlitePath and runs
// PRAGMA wal_checkpoint(TRUNCATE) if the database is currently in WAL mode.
func CheckpointTruncatePath(ctx context.Context, sqlitePath string) (WALCheckpointResult, error) {
	var res WALCheckpointResult
	if strings.TrimSpace(sqlitePath) == "" {
		return res, nil
	}
	absPath, err := filepath.Abs(sqlitePath)
	if err != nil {
		return res, fmt.Errorf("resolve sqlite path: %w", err)
	}
	u := &url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(absPath),
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", fmt.Sprintf("journal_size_limit(%d)", DefaultJournalSizeLimitBytes))
	u.RawQuery = q.Encode()

	sqlDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		return res, fmt.Errorf("open sqlite for wal checkpoint: %w", err)
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	var journalMode string
	if err := sqlDB.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		return res, fmt.Errorf("inspect journal_mode for wal checkpoint: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(journalMode), "wal") {
		return res, nil
	}
	if _, err := sqlDB.ExecContext(ctx, fmt.Sprintf("PRAGMA journal_size_limit = %d", DefaultJournalSizeLimitBytes)); err != nil {
		return res, fmt.Errorf("set journal_size_limit for wal checkpoint: %w", err)
	}
	if err := sqlDB.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(
		&res.Busy, &res.LogFrames, &res.CheckpointedFrames,
	); err != nil {
		return res, fmt.Errorf("wal checkpoint truncate: %w", err)
	}
	return res, nil
}
