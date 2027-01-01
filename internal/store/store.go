// Package store is the daemon's single SQLite store: one file under
// $XDG_STATE_HOME/harness, opened before the supervisor starts, migrated
// forward by goose from files embedded in the binary, and written by the
// daemon alone. Nothing outside this package imports a SQL driver.
//
// Governing: ADR-0037 (one embedded SQLite database owned by the daemon).
//
// @joestump-agent 01/01/2027 - Added with the provenance sampler (harness#1041).
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/pressly/goose/v3"
)

// migrations are the embedded schema changes, numbered and forward-only.
//
//go:embed migrations/*.sql
var migrations embed.FS

// Governing: ADR-0037
const (
	// FileName is the database inside the state directory.
	FileName = "harness.db"
	// DirMode and FileMode are what the state directory and every file in it
	// carry: the store is the daemon's alone.
	DirMode  fs.FileMode = 0o700
	FileMode fs.FileMode = 0o600
	// quickCheckLimit is the size under which every boot runs quick_check.
	quickCheckLimit = 256 << 20
	// backupsKept is how many pre-migration backups survive.
	backupsKept = 3
	// backupTime is the timestamp in a backup's name: sortable, and free of
	// the separators some filesystems refuse.
	backupTime = "20060102T150405Z"
)

// ErrNewerDatabase reports a database whose schema version is above the
// newest migration this binary carries: a downgraded daemon. Nothing was
// written, and the file is as the newer binary left it.
var ErrNewerDatabase = errors.New("database is newer than this binary's migrations")

// OpenOptions configures Open. Tests inject a migration set and a clock.
type OpenOptions struct {
	// Path is the database file. Relative paths are made absolute against
	// the process's working directory.
	Path string
	// Migrations is a directory of migration files at its root. Nil selects
	// the embedded set.
	Migrations fs.FS
	// GoMigrations are goose Go migrations, run in version order with the
	// SQL files (ADR-0037: data migrations in Go). Nil for none.
	GoMigrations []*goose.Migration
	// Now stamps backups. Nil for time.Now.
	Now func() time.Time
}

// Store is the open database. Its narrow parts are reached through methods
// named for them; this slice carries Provenance, and ADR-0037's State,
// Ledger, Traces, MCPCalls, Evals and Skills follow.
type Store struct {
	path    string
	version int64
	db      *sql.DB
	prov    *sqliteProvenance
}

// DefaultPath returns $XDG_STATE_HOME/harness/harness.db, falling back to
// ~/.local/state/harness/harness.db, beside the detached daemon's log.
func DefaultPath() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "harness", FileName)
}

// Open prepares the store at o.Path and returns it: the file and its
// directory carry the right modes, an existing file is checked, its version
// is read, a pending migration is preceded by a backup, and the migrations
// run to completion on a dedicated connection before anything else sees the
// database. A database ahead of this binary, a failed check and a failed
// migration are errors; nothing is recreated in their place.
func Open(ctx context.Context, o OpenOptions) (*Store, error) {
	if o.Path == "" {
		return nil, errors.New("store: no path")
	}
	path, err := filepath.Abs(o.Path)
	if err != nil {
		return nil, fmt.Errorf("store: %s: %w", o.Path, err)
	}
	if o.Migrations == nil {
		sub, err := fs.Sub(migrations, "migrations")
		if err != nil {
			return nil, err
		}
		o.Migrations = sub
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if err := os.MkdirAll(filepath.Dir(path), DirMode); err != nil {
		return nil, fmt.Errorf("store: create %s: %w", filepath.Dir(path), err)
	}
	fresh, err := prepareFile(path)
	if err != nil {
		return nil, err
	}
	// The migration connection is the only one until it has finished.
	mdb, err := driver.Open(dsn(path, fresh), initFileModes(path))
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	mdb.SetMaxOpenConns(1)
	mdb.SetMaxIdleConns(1)
	version, merr := migrate(ctx, mdb, o, path, fresh)
	if err := mdb.Close(); merr == nil {
		merr = err
	}
	if merr != nil {
		return nil, merr
	}
	db, err := driver.Open(dsn(path, false), initFileModes(path))
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return &Store{path: path, version: version, db: db, prov: &sqliteProvenance{db: db}}, nil
}

// Path is the database file.
func (s *Store) Path() string { return s.path }

// Version is the schema version the store was brought to at open. Only the
// daemon writes, and it migrates at boot, so this holds until Close.
func (s *Store) Version() int64 { return s.version }

// Provenance is the session git provenance part of the store.
//
// Governing: SPEC-0007 REQ "Session Git Provenance".
func (s *Store) Provenance() ProvenanceStore { return s.prov }

// Backup writes a consistent, compacted copy of the store to path. It runs
// VACUUM INTO outside any transaction, so it works while the daemon runs.
func (s *Store) Backup(ctx context.Context, path string) error {
	_, err := vacuumInto(ctx, s.db, path)
	return err
}

// Close closes the store. The last connection checkpoints the WAL and
// removes it, so a clean stop leaves the one file.
func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	s.prov = nil
	return err
}

// String is where the store lives.
func (s *Store) String() string { return "store:" + s.path }

// prepareFile makes sure the database file exists with FileMode, creating
// it empty when missing, and reports whether it holds no page yet. A
// 0-byte file is the database SQLite would create on first write: treated
// as new, auto_vacuum is set before the first page exists.
func prepareFile(path string) (fresh bool, err error) {
	fi, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, FileMode)
		if err != nil {
			return false, fmt.Errorf("store: create %s: %w", path, err)
		}
		return true, f.Close()
	case err != nil:
		return false, fmt.Errorf("store: stat %s: %w", path, err)
	case fi.IsDir():
		return false, fmt.Errorf("store: %s is a directory", path)
	}
	if err := os.Chmod(path, FileMode); err != nil {
		return false, fmt.Errorf("store: chmod %s: %w", path, err)
	}
	return fi.Size() == 0, nil
}

// initFileModes is the connection-init callback: extensions register here
// when the store gains them (ADR-0037: one init callback). Today it gives
// the WAL index file the database file's mode, which the driver's `modeof`
// parameter cannot reach: the index is opened outside the VFS's file-open
// path. The WAL itself takes the mode from `modeof`.
func initFileModes(path string) func(*sqlite3.Conn) error {
	return func(*sqlite3.Conn) error {
		// Not worth a boot's refusal: the index holds page numbers, never
		// a record.
		_ = os.Chmod(path+"-shm", FileMode)
		return nil
	}
}

// dsn is the connection string for path. Every connection the pool opens
// runs the pragmas ADR-0037 names. auto_vacuum takes effect only while the
// file has no pages, so it is set when the file is new — and first, because
// switching to WAL writes the first page.
func dsn(path string, fresh bool) string {
	q := url.Values{}
	if fresh {
		q.Add("_pragma", "auto_vacuum(INCREMENTAL)")
	}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Set("modeof", path)
	u := &url.URL{Scheme: "file", Path: path}
	u.RawQuery = q.Encode()
	return u.String()
}

// migrate brings the database at path to the newest embedded version on
// db, the dedicated connection, and returns that version. It writes nothing
// before it has read the version and found the file sound.
func migrate(ctx context.Context, db *sql.DB, o OpenOptions, path string, fresh bool) (int64, error) {
	if err := db.PingContext(ctx); err != nil {
		if fresh {
			return 0, fmt.Errorf("store: open %s: %w", path, err)
		}
		// A file that was a store and no longer opens is the corruption
		// case, named as such: the daemon stops, and says where the way back is.
		return 0, fmt.Errorf("store: %s cannot be opened: %w; restore the newest backup, %s", path, err, newestBackup(path))
	}
	if fi, err := os.Stat(path); err == nil && !fresh && fi.Size() < quickCheckLimit {
		if err := quickCheck(ctx, db); err != nil {
			return 0, fmt.Errorf("store: %s fails quick_check: %v; restore the newest backup, %s", path, err, newestBackup(path))
		}
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, db, o.Migrations,
		goose.WithDisableGlobalRegistry(true),
		goose.WithGoMigrations(o.GoMigrations...),
	)
	if err != nil {
		return 0, fmt.Errorf("store: migrations: %w", err)
	}
	current, target, err := p.GetVersions(ctx)
	if err != nil {
		return 0, fmt.Errorf("store: read version of %s: %w", path, err)
	}
	if current > target {
		return 0, fmt.Errorf("store: %s is at schema version %d, above this binary's newest migration %d: %w", path, current, target, ErrNewerDatabase)
	}
	pending, err := p.HasPending(ctx)
	if err != nil {
		return 0, fmt.Errorf("store: read version of %s: %w", path, err)
	}
	var backup string
	if pending && !fresh {
		if backup, err = backupBefore(ctx, db, path, current, o.Now); err != nil {
			return 0, err
		}
	}
	results, err := p.Up(ctx)
	if err != nil {
		return 0, migrationError(ctx, p, err, backup)
	}
	if len(results) > 0 {
		current = results[len(results)-1].Source.Version
	}
	return current, nil
}

// quickCheck runs PRAGMA quick_check and reports the first finding.
func quickCheck(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA quick_check`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var finding string
		if err := rows.Scan(&finding); err != nil {
			return err
		}
		if finding != "ok" {
			return errors.New(finding)
		}
	}
	return rows.Err()
}

// backupBefore checkpoints the WAL and writes the pre-migration backup
// beside the database, named for the moment and the version it holds. The
// newest backupsKept survive.
func backupBefore(ctx context.Context, db *sql.DB, path string, version int64, now func() time.Time) (string, error) {
	bdir := filepath.Join(filepath.Dir(path), "backups")
	if err := os.MkdirAll(bdir, DirMode); err != nil {
		return "", fmt.Errorf("store: create %s: %w", bdir, err)
	}
	// Every committed page goes into the file before it is copied, so the
	// backup alone restores the whole pre-upgrade state.
	if _, err := db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return "", fmt.Errorf("store: checkpoint before backup: %w", err)
	}
	target := filepath.Join(bdir, fmt.Sprintf("harness-%s-v%d.db", now().UTC().Format(backupTime), version))
	// A backup of the same second holds the same state, from an attempt that
	// got no further; VACUUM INTO refuses to overwrite.
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("store: replace %s: %w", target, err)
	}
	if _, err := vacuumInto(ctx, db, target); err != nil {
		return "", err
	}
	if err := pruneBackups(bdir); err != nil {
		return target, err
	}
	return target, nil
}

// vacuumInto copies the database db reads into path, with FileMode.
func vacuumInto(ctx context.Context, db *sql.DB, path string) (string, error) {
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return "", fmt.Errorf("store: backup to %s: %w", path, err)
	}
	if err := os.Chmod(path, FileMode); err != nil {
		return "", fmt.Errorf("store: backup to %s: %w", path, err)
	}
	return path, nil
}

// pruneBackups keeps the newest backupsKept backups in dir and removes the
// rest. The names sort by time, so the newest are last.
func pruneBackups(dir string) error {
	names, err := fs.Glob(os.DirFS(dir), "harness-*-v*.db")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names[:max(0, len(names)-backupsKept)] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("store: prune backup %s: %w", name, err)
		}
	}
	return nil
}

// newestBackup names the newest backup beside the database at path, or
// says there is none.
func newestBackup(path string) string {
	names, err := fs.Glob(os.DirFS(filepath.Dir(path)), "backups/harness-*-v*.db")
	if err != nil || len(names) == 0 {
		return filepath.Join(filepath.Dir(path), "backups") + " (none yet)"
	}
	sort.Strings(names)
	return filepath.Join(filepath.Dir(path), names[len(names)-1])
}

// migrationError names the failed migration, the error, the version the
// database was left at and the backup, as ADR-0037 requires of the exit.
func migrationError(ctx context.Context, p *goose.Provider, err error, backup string) error {
	var partial *goose.PartialError
	if !errors.As(err, &partial) || partial.Failed == nil || partial.Failed.Source == nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	msg := fmt.Sprintf("store: migration %d (%s) failed: %v", partial.Failed.Source.Version, filepath.Base(partial.Failed.Source.Path), partial.Err)
	if reached, verr := p.GetDBVersion(ctx); verr == nil {
		msg += fmt.Sprintf("; database left at version %d", reached)
	}
	if backup != "" {
		msg += fmt.Sprintf("; pre-migration backup at %s", backup)
	}
	return errors.New(msg)
}
