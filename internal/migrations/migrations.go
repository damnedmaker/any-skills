// Package migrations applies the embedded goose migrations at startup and takes
// a database down again on request.
//
// Every migration after floor carries a Down section; the ones up to it are
// forward-only. Postgres runs under a session advisory lock so concurrent
// replicas migrate one at a time; SQLite migrates under BEGIN IMMEDIATE on a
// sidecar lock database (see lockSQLite).
package migrations

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// lockTimeout bounds how long a SQLite start waits for another migrator.
const lockTimeout = 60 * time.Second

// Backoff bounds for retrying a busy SQLite call.
const (
	backoffStart = time.Millisecond
	backoffMax   = 100 * time.Millisecond
)

// floor is the last forward-only migration: Down never goes below it, since
// goose would record a file without a Down section as reverted and do nothing.
const floor = 5

// driveVolumeLen is the length of a Windows drive volume name such as "C:".
const driveVolumeLen = 2

// FileURI is the file: URI of the SQLite file at path, percent-escaped so a name
// holding ?, # or % still names that file. Exported so config and the store
// escape paths identically to the migrator.
func FileURI(path string) string {
	return "file:" + (&url.URL{Path: uriPath(filepath.ToSlash(path), filepath.VolumeName(path))}).EscapedPath()
}

// SQLiteDSN builds the DSN for the database at path with the given raw query
// parameters (for example "_pragma=busy_timeout(5000)").
func SQLiteDSN(path string, params ...string) string {
	return FileURI(path) + "?" + strings.Join(params, "&")
}

// openSQLiteFile opens path as its own handle whose every pooled connection has
// busy_timeout set (so a writer outside the migrator never surfaces SQLITE_BUSY)
// and foreign_keys as given.
func openSQLiteFile(path string, foreignKeys bool) (*sql.DB, error) {
	fk := 0
	if foreignKeys {
		fk = 1
	}
	db, err := sql.Open("sqlite", SQLiteDSN(path,
		fmt.Sprintf("_pragma=busy_timeout(%d)", lockTimeout.Milliseconds()),
		fmt.Sprintf("_pragma=foreign_keys(%d)", fk)))
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	return db, nil
}

// uriPath turns a slash-separated path and its volume name into the path part
// of a file: URI. A drive letter gets a leading slash (C:/dir/f.db becomes
// /C:/dir/f.db); a UNC path keeps its two slashes behind the empty authority
// (//host/share/f.db becomes ////host/share/f.db, not host as authority).
func uriPath(slashPath, volume string) string {
	switch {
	case len(volume) == driveVolumeLen && strings.HasSuffix(volume, ":"):
		return "/" + slashPath
	case strings.HasPrefix(slashPath, "//"):
		return "//" + slashPath
	}
	return slashPath
}

// FilePath is the OS path named by the percent-decoded path of a file: URI,
// the inverse of FileURI: on Windows "/C:/f.db" is "C:\f.db" and
// "////host/share/f.db" is a UNC path.
func FilePath(decoded string) string {
	return filepath.FromSlash(fromURIPath(decoded, runtime.GOOS == "windows"))
}

// fromURIPath undoes uriPath on a slash path; GOOS-independent so every OS
// tests the Windows rules.
func fromURIPath(p string, windows bool) string {
	if !windows {
		return p
	}
	switch {
	case strings.HasPrefix(p, "////"):
		return p[2:]
	case strings.HasPrefix(p, "///"):
		p = p[2:]
	}
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' && isASCIILetter(p[1]) {
		return p[1:]
	}
	return p
}

func isASCIILetter(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

// isBusy reports whether err is SQLite's SQLITE_BUSY (any extended code).
func isBusy(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_BUSY
}

// retryBusy calls fn until it stops returning SQLITE_BUSY, backing off
// exponentially, for at most lockTimeout or until ctx ends.
func retryBusy(ctx context.Context, fn func() error) error {
	deadline := time.Now().Add(lockTimeout)
	for delay := backoffStart; ; delay = min(delay*2, backoffMax) {
		err := fn()
		if !isBusy(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// sqliteFile returns the on-disk path of db's main database ("" for in-memory)
// and whether the caller's connections enforce foreign keys. The caller's
// connection may carry no busy_timeout, and the query needs the schema lock, so
// while another process migrates it can hit SQLITE_BUSY; it is retried with
// backoff instead of setting a pragma on the caller's pool.
func sqliteFile(ctx context.Context, db *sql.DB) (path string, foreignKeys bool, err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", false, fmt.Errorf("caller connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	err = retryBusy(ctx, func() error {
		return conn.QueryRowContext(ctx, `SELECT
			(SELECT file FROM pragma_database_list WHERE name = 'main'),
			(SELECT foreign_keys FROM pragma_foreign_keys)`).Scan(&path, &foreignKeys)
	})
	if err != nil {
		return "", false, fmt.Errorf("locate database file: %w", err)
	}
	return path, foreignKeys, nil
}

// lockSQLite takes a cross-process migration lock for the SQLite file at path
// and returns its release. goose reads the schema version before it opens the
// migration transaction, so two starts could both try to apply; and goose's own
// writes cannot run under a BEGIN IMMEDIATE on the main file (they would block
// on it). So the lock lives in a sidecar SQLite database next to the file:
// BEGIN IMMEDIATE there is exclusive across processes and goroutines, works on
// every OS SQLite does, and is dropped by the OS if the holder dies.
func lockSQLite(ctx context.Context, path string) (func(), error) {
	ldb, err := openSQLiteFile(path+".migrate-lock", false)
	if err != nil {
		return nil, err
	}
	conn, err := ldb.Conn(ctx)
	if err != nil {
		_ = ldb.Close()
		return nil, fmt.Errorf("lock connection: %w", err)
	}
	release := func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		_ = conn.Close()
		_ = ldb.Close()
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		release()
		return nil, fmt.Errorf("begin immediate: %w", err)
	}
	return release, nil
}

// Driver names a supported database backend.
type Driver string

// Supported drivers.
const (
	SQLite   Driver = "sqlite"
	Postgres Driver = "postgres"
)

//go:embed sqlite/*.sql postgres/*.sql
var files embed.FS

// Run applies pending migrations for driver (SQLite or Postgres) and returns
// the schema version now in effect. It fails when the database is newer than the
// newest migration of this binary, unless allowNewer is set.
func Run(ctx context.Context, db *sql.DB, driver Driver, allowNewer bool) (int64, error) {
	latest, err := Latest(driver)
	if err != nil {
		return 0, fmt.Errorf("migrations: %w", err)
	}
	v, err := onEmbedded(driver, func(fsys fs.FS) (int64, error) { return up(ctx, db, driver, fsys) })
	switch {
	case err != nil:
		return 0, err
	case v <= latest:
	case allowNewer:
		slog.WarnContext(ctx, "database schema is newer than this binary knows", "database_version", v, "known_version", latest)
	default:
		return 0, fmt.Errorf("migrations: the database is at schema version %d, newer than version %d, the newest this binary knows: "+
			"run the release that migrated it, take the schema down with that release's migrate down, restore a backup, or set database.unsafe_allow_newer_schema to start anyway", v, latest)
	}
	return v, nil
}

// Down reverts the migrations after target, newest first, and returns target. It
// fails when target is below floor or above the newest migration of this binary,
// when a migration to revert is unknown to this binary, and when the database
// does not end at target.
func Down(ctx context.Context, db *sql.DB, driver Driver, target int64) (int64, error) {
	return onEmbedded(driver, func(fsys fs.FS) (int64, error) { return down(ctx, db, driver, fsys, target) })
}

// onEmbedded runs move on the embedded migrations of driver.
func onEmbedded(driver Driver, move func(fs.FS) (int64, error)) (int64, error) {
	fsys, err := fs.Sub(files, string(driver))
	if err != nil {
		return 0, fmt.Errorf("migrations: embedded %s: %w", driver, err)
	}
	v, err := move(fsys)
	if err != nil {
		return 0, fmt.Errorf("migrations: %w", err)
	}
	return v, nil
}

func up(ctx context.Context, db *sql.DB, driver Driver, fsys fs.FS) (int64, error) {
	return apply(ctx, db, driver, fsys, func(p *goose.Provider) error {
		_, err := p.Up(ctx)
		return err
	})
}

func down(ctx context.Context, db *sql.DB, driver Driver, fsys fs.FS, target int64) (int64, error) {
	if target < floor {
		return 0, fmt.Errorf("cannot go down to version %d: migrations up to %d are forward-only, restore a backup instead", target, floor)
	}
	v, err := apply(ctx, db, driver, fsys, func(p *goose.Provider) error {
		sources := p.ListSources()
		if latest := sources[len(sources)-1].Version; target > latest {
			return fmt.Errorf("version %d is above the newest migration %d of this binary", target, latest)
		}
		_, err := p.DownTo(ctx, target)
		return err
	})
	if err == nil && v != target {
		err = fmt.Errorf("cannot go down to version %d: the database is at version %d", target, v)
	}
	return v, err
}

// apply runs move on goose over fsys, locked against other migrators, and
// returns the version afterwards.
func apply(ctx context.Context, db *sql.DB, driver Driver, fsys fs.FS, move func(*goose.Provider) error) (int64, error) {
	migrator := db
	var (
		dialect goose.Dialect
		opts    []goose.ProviderOption
	)
	switch driver {
	case SQLite:
		dialect = goose.DialectSQLite3
	case Postgres:
		dialect = goose.DialectPostgres
		locker, err := lock.NewPostgresSessionLocker()
		if err != nil {
			return 0, fmt.Errorf("locker: %w", err)
		}
		opts = append(opts, goose.WithSessionLocker(locker))
	default:
		return 0, fmt.Errorf("unknown driver %q", driver)
	}
	if driver == SQLite {
		// In-memory databases have no file, are private to one handle, and
		// need neither lock nor a second handle. A file database migrates
		// through a private handle so the caller's pool is left untouched.
		path, fk, err := sqliteFile(ctx, db)
		if err != nil {
			return 0, err
		}
		if path != "" {
			mdb, err := openSQLiteFile(path, fk)
			if err != nil {
				return 0, err
			}
			defer func() { _ = mdb.Close() }()
			migrator = mdb
			release, err := lockSQLite(ctx, path)
			if err != nil {
				return 0, fmt.Errorf("lock: %w", err)
			}
			defer release()
		}
	}
	p, err := goose.NewProvider(dialect, migrator, fsys, opts...)
	if err != nil {
		return 0, fmt.Errorf("goose provider: %w", err)
	}
	if err := move(p); err != nil {
		return 0, fmt.Errorf("migrate: %w", err)
	}
	v, err := p.GetDBVersion(ctx)
	if err != nil {
		return 0, fmt.Errorf("read version: %w", err)
	}
	return v, nil
}

// Latest returns the newest migration version this binary embeds for driver.
func Latest(driver Driver) (int64, error) {
	entries, err := fs.ReadDir(files, string(driver))
	if err != nil {
		return 0, fmt.Errorf("unknown driver %q", driver)
	}
	var latest int64
	for _, e := range entries {
		n, err := version(e.Name())
		if err != nil {
			return 0, err
		}
		latest = max(latest, n)
	}
	return latest, nil
}

// version is the number a migration file name starts with.
func version(name string) (int64, error) {
	v, _, _ := strings.Cut(name, "_")
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("migration %s: %w", name, err)
	}
	return n, nil
}
