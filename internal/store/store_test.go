package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ncruces/go-sqlite3/driver"
)

// embeddedSQL reads one of the embedded migrations, so an injected set is
// the real one plus a change.
func embeddedSQL(t *testing.T, name string) string {
	t.Helper()
	b, err := migrations.ReadFile("migrations/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// laterMigration is a schema change a later binary might carry: a nullable
// column on the append-heavy table, as ADR-0037 allows.
const laterMigration = `-- +goose Up
ALTER TABLE provenance_sessions ADD COLUMN note TEXT NOT NULL DEFAULT '';
`

// failingMigration adds its column, then fails in its second statement.
const failingMigration = `-- +goose Up
ALTER TABLE provenance_sessions ADD COLUMN doomed INTEGER NOT NULL DEFAULT 0;
UPDATE no_such_table SET x = 1;
`

func migrationSet(files map[string]string) fs.FS {
	m := fstest.MapFS{}
	for name, body := range files {
		m[name] = &fstest.MapFile{Data: []byte(body)}
	}
	return m
}

func onlyProvenance(t *testing.T) fs.FS {
	t.Helper()
	return migrationSet(map[string]string{"00001_provenance.sql": embeddedSQL(t, "00001_provenance.sql")})
}

var fixedClock = func() time.Time { return time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC) }

// Commit ids as git prints them: 40 hex digits.
var (
	h0 = strings.Repeat("a", 40)
	h1 = strings.Repeat("b", 40)
)

func openAt(t *testing.T, path string, migs fs.FS) (*Store, error) {
	t.Helper()
	return Open(context.Background(), OpenOptions{Path: path, Migrations: migs, Now: fixedClock})
}

func mustOpen(t *testing.T, path string, migs fs.FS) *Store {
	t.Helper()
	s, err := openAt(t, path, migs)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	return s
}

func pragma(t *testing.T, db *sql.DB, p string) string {
	t.Helper()
	var v string
	if err := db.QueryRow("PRAGMA " + p).Scan(&v); err != nil {
		t.Fatalf("pragma %s: %v", p, err)
	}
	return v
}

// openRaw opens a database file with the store's driver, the way an
// operator's sqlite3 shell would: no migrations, no checks.
func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := driver.Open(dsn(path, false))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// gooseVersion reads the version a database file reports.
func gooseVersion(t *testing.T, path string) (version int64) {
	t.Helper()
	db := openRaw(t, path)
	defer db.Close()
	if err := db.QueryRow(`SELECT max(version_id) FROM goose_db_version`).Scan(&version); err != nil {
		t.Fatalf("read version of %s: %v", path, err)
	}
	return version
}

// columnMissing reports whether table has no column of that name.
func columnMissing(t *testing.T, db *sql.DB, table, column string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 0
}

func TestOpenFreshCreatesTheStoreWithItsModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes")
	}
	path := filepath.Join(t.TempDir(), "state", "harness", FileName)
	s := mustOpen(t, path, nil)
	defer s.Close()
	if s.Version() != 1 {
		t.Errorf("version = %d, want 1", s.Version())
	}
	db := s.prov.db
	for p, want := range map[string]string{"journal_mode": "wal", "synchronous": "2", "foreign_keys": "1", "auto_vacuum": "2", "busy_timeout": "5000"} {
		if got := pragma(t, db, p); got != want {
			t.Errorf("pragma %s = %s, want %s", p, got, want)
		}
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		fi, err := os.Stat(path + suffix)
		if err != nil {
			t.Fatalf("stat %s%s: %v", path, suffix, err)
		}
		if got := fi.Mode().Perm(); got != FileMode {
			t.Errorf("%s%s mode = %o, want %o", path, suffix, got, FileMode)
		}
	}
	fi, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != DirMode {
		t.Errorf("state dir mode = %o, want %o", got, DirMode)
	}
	// A write is what opens the WAL and its index.
	if err := s.Provenance().Record(context.Background(), Sample{Harness: "coder", Session: "s1", Workdir: "/w", Head: h0, At: fixedClock()}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "backups")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a fresh store wrote a backup: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("WAL survives a clean close: %v", err)
	}
}

func TestOpenRefusesNewerDatabaseAndWritesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	// A newer binary's store: the embedded migration plus one more.
	newer := migrationSet(map[string]string{
		"00001_provenance.sql": embeddedSQL(t, "00001_provenance.sql"),
		"00002_note.sql":       laterMigration,
	})
	s := mustOpen(t, path, newer)
	if err := s.Provenance().Record(context.Background(), Sample{Harness: "coder", Session: "s1", Workdir: "/w", Branch: "main", Head: h0, At: fixedClock()}); err != nil {
		t.Fatal(err)
	}
	if s.Version() != 2 {
		t.Fatalf("version = %d, want 2", s.Version())
	}
	s.Close()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("WAL survives a clean close: %v", err)
	}

	_, err = openAt(t, path, onlyProvenance(t))
	if !errors.Is(err, ErrNewerDatabase) {
		t.Fatalf("open refused with %v, want ErrNewerDatabase", err)
	}
	for _, want := range []string{path, "version 2", "migration 1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("refused open changed the database file")
	}
	if _, err := os.Stat(filepath.Join(dir, "backups")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("refused open wrote a backup: %v", err)
	}
	if got := gooseVersion(t, path); got != 2 {
		t.Errorf("version after refusal = %d, want 2", got)
	}
}

// The upgrade test every migration must keep passing: a store written by
// the previous schema opens under the next, with its rows intact.
func TestOpenUpgradesAnExistingStoreWithoutBreakingIt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	old := mustOpen(t, path, onlyProvenance(t))
	ctx := context.Background()
	at := fixedClock()
	for _, s := range []Sample{
		{Harness: "coder", Session: "s1", Adapter: "crush", Workdir: "/w", Origin: "https://h/x.git", Branch: "main", Head: h0, At: at},
		{Harness: "coder", Session: "s1", Adapter: "crush", Workdir: "/w", Branch: "feat/x", Head: h1, At: at.Add(time.Minute)},
		{Harness: "coder", Session: "s2", Adapter: "crush", Workdir: "/plain", At: at},
	} {
		if err := old.Provenance().Record(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	want, err := old.Provenance().Sessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	old.Close()

	next := migrationSet(map[string]string{
		"00001_provenance.sql": embeddedSQL(t, "00001_provenance.sql"),
		"00002_note.sql":       laterMigration,
	})
	s := mustOpen(t, path, next)
	defer s.Close()
	if s.Version() != 2 {
		t.Errorf("version = %d, want 2", s.Version())
	}
	if columnMissing(t, s.prov.db, "provenance_sessions", "note") {
		t.Error("migration 2 did not add its column")
	}
	got, err := s.Provenance().Sessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("sessions after upgrade = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Harness != want[i].Harness || got[i].Session != want[i].Session || got[i].Workdir != want[i].Workdir || got[i].Origin != want[i].Origin || len(got[i].Pairs) != len(want[i].Pairs) {
			t.Errorf("record %d changed across the upgrade: %+v became %+v", i, want[i], got[i])
			continue
		}
		for j := range want[i].Pairs {
			if got[i].Pairs[j] != want[i].Pairs[j] {
				t.Errorf("record %d pair %d changed across the upgrade: %+v became %+v", i, j, want[i].Pairs[j], got[i].Pairs[j])
			}
		}
	}

	// The pre-upgrade state is on disk, whole, under the version it held.
	backup := filepath.Join(dir, "backups", "harness-20270101T120000Z-v1.db")
	fi, err := os.Stat(backup)
	if err != nil {
		t.Fatalf("pre-migration backup: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != FileMode {
		t.Errorf("backup mode = %o, want %o", fi.Mode().Perm(), FileMode)
	}
	bdb := openRaw(t, backup)
	defer bdb.Close()
	if got := pragma(t, bdb, "quick_check"); got != "ok" {
		t.Errorf("backup quick_check = %q, want ok", got)
	}
	if !columnMissing(t, bdb, "provenance_sessions", "note") {
		t.Error("backup carries the upgrade it precedes")
	}
	bdb.Close()
	if got := gooseVersion(t, backup); got != 1 {
		t.Errorf("backup version = %d, want 1", got)
	}

	// Reopening with nothing pending writes no second backup.
	s.Close()
	again := mustOpen(t, path, next)
	again.Close()
	names, _ := fs.Glob(os.DirFS(filepath.Join(dir, "backups")), "*.db")
	if len(names) != 1 {
		t.Errorf("backups = %v, want the one", names)
	}
}

func TestOpenFailingMigrationStopsBeforeItAndKeepsTheBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	old := mustOpen(t, path, onlyProvenance(t))
	ctx := context.Background()
	if err := old.Provenance().Record(ctx, Sample{Harness: "coder", Session: "s1", Workdir: "/w", Branch: "main", Head: h0, At: fixedClock()}); err != nil {
		t.Fatal(err)
	}
	old.Close()

	broken := migrationSet(map[string]string{
		"00001_provenance.sql": embeddedSQL(t, "00001_provenance.sql"),
		"00002_fails.sql":      failingMigration,
	})
	_, err := openAt(t, path, broken)
	if err == nil {
		t.Fatal("a failing migration opened the store")
	}
	for _, want := range []string{"migration 2 (00002_fails.sql) failed", "no_such_table", "database left at version 1", filepath.Join(dir, "backups", "harness-20270101T120000Z-v1.db")} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}

	// The same file, opened at the version it was left at, shows none of
	// the failed migration: the column its first statement adds is absent.
	after := mustOpen(t, path, onlyProvenance(t))
	defer after.Close()
	if after.Version() != 1 {
		t.Errorf("version after failure = %d, want 1", after.Version())
	}
	if !columnMissing(t, after.prov.db, "provenance_sessions", "doomed") {
		t.Error("the failed migration's first statement was kept")
	}
	got, err := after.Provenance().Sessions(ctx)
	if err != nil || len(got) != 1 || len(got[0].Pairs) != 1 {
		t.Errorf("records after failure = %+v, %v", got, err)
	}
	backup := filepath.Join(dir, "backups", "harness-20270101T120000Z-v1.db")
	bdb := openRaw(t, backup)
	defer bdb.Close()
	if got := pragma(t, bdb, "quick_check"); got != "ok" {
		t.Errorf("backup quick_check = %q, want ok", got)
	}
	bdb.Close()
	if got := gooseVersion(t, backup); got != 1 {
		t.Errorf("backup version = %d, want 1", got)
	}
}

func TestOpenStopsOnACorruptStoreAndNamesTheBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	s := mustOpen(t, path, nil)
	s.Close()
	// A page of a sound file overwritten: a disk that lies, as ADR-0037 says.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	page := 4096
	if len(b) < 3*page {
		t.Fatalf("store is %d bytes; expected at least three pages", len(b))
	}
	for i := 2 * page; i < 2*page+page; i++ {
		b[i] = 0xff
	}
	if err := os.WriteFile(path, b, FileMode); err != nil {
		t.Fatal(err)
	}
	_, err = openAt(t, path, nil)
	if err == nil {
		t.Fatal("a corrupt store opened")
	}
	for _, want := range []string{path, "restore the newest backup", "(none yet)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() == 0 {
		t.Error("the corrupt store was replaced by an empty one")
	}
}

// Governing: ADR-0037 "Forward-only".
func TestEmbeddedMigrationsAreForwardOnlyAndNumbered(t *testing.T) {
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	next := int64(1)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".sql") {
			t.Errorf("%s is not a .sql file", e.Name())
			continue
		}
		var version int64
		if _, err := fmt.Sscanf(e.Name(), "%05d_", &version); err != nil {
			t.Errorf("%s does not start with a five-digit version: %v", e.Name(), err)
			continue
		}
		if version != next {
			t.Errorf("%s has version %d; migrations run from 1 without gaps, expected %d", e.Name(), version, next)
		}
		next = version + 1
		body := embeddedSQL(t, e.Name())
		if strings.Contains(body, "-- +goose Down") {
			t.Errorf("%s has a Down section; the way back is the pre-migration backup", e.Name())
		}
		if !strings.Contains(body, "-- +goose Up") {
			t.Errorf("%s has no Up section", e.Name())
		}
	}
}

// Governing: ADR-0037 "the daemon package has no call to a goose down
// method": checked over the source, since the store and the daemon tree
// are the only places that could.
func TestNoGooseDownCall(t *testing.T) {
	for _, dir := range []string{".", "../../cmd/harness"} {
		fset := token.NewFileSet()
		pkgs, err := parser.ParseDir(fset, dir, func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, pkg := range pkgs {
			for name, file := range pkg.Files {
				ast.Inspect(file, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					switch sel.Sel.Name {
					case "Down", "DownTo", "DownContext", "DownToContext", "ApplyVersion":
						t.Errorf("%s:%d calls goose down method %s", filepath.Base(name), fset.Position(call.Pos()).Line, sel.Sel.Name)
					}
					return true
				})
			}
		}
	}
}

func TestPruneBackupsKeepsTheNewestThree(t *testing.T) {
	dir := t.TempDir()
	names := []string{
		"harness-20261230T000000Z-v1.db",
		"harness-20261231T000000Z-v2.db",
		"harness-20270101T000000Z-v3.db",
		"harness-20270102T000000Z-v4.db",
		"harness-20270103T000000Z-v5.db",
		"unrelated.db",
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), nil, FileMode); err != nil {
			t.Fatal(err)
		}
	}
	if err := pruneBackups(dir); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		_, err := os.Stat(filepath.Join(dir, n))
		gone := errors.Is(err, fs.ErrNotExist)
		switch n {
		case names[0], names[1]:
			if !gone {
				t.Errorf("%s survived pruning", n)
			}
		default:
			if gone {
				t.Errorf("%s was pruned", n)
			}
		}
	}
}

func TestDefaultPathFollowsXDGStateHome(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/xdg")
	if got, want := DefaultPath(), "/xdg/harness/harness.db"; got != want {
		t.Errorf("DefaultPath() = %q, want %q", got, want)
	}
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "/home/someone")
	if got, want := DefaultPath(), "/home/someone/.local/state/harness/harness.db"; got != want {
		t.Errorf("DefaultPath() = %q, want %q", got, want)
	}
}
