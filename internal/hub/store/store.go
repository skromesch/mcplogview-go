// Package store keeps the hub's users, sessions, tokens, projects, member
// rules, grants and audit log in SQLite. Several processes may use the same
// file; every check-then-write step runs in one transaction that takes the
// write lock when it starts.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite" // pure-Go driver, no CGO
)

var (
	ErrNotFound  = errors.New("not found")
	ErrExists    = errors.New("already exists")
	ErrLastAdmin = errors.New("this is the last system administrator")
	// ErrLocalAdmin is returned when the local admin would be disabled or
	// demoted; it is controlled by the settings only.
	ErrLocalAdmin = errors.New("the local admin is controlled by the settings")
)

// LocalAdminID is the user id of the local admin. Its row exists only while
// the local admin is configured.
const LocalAdminID = "local:admin"

// Store is a handle on the database. It is safe for concurrent use.
type Store struct {
	db  *sql.DB
	now func() time.Time

	canSignIn func(User) bool // nil: everybody
}

// SetSignIn tells the store who can sign in with the settings in effect, so
// that it does not count others as system administrators who could take over.
// f must not use the store. Call it before the store is shared.
func (s *Store) SetSignIn(f func(User) bool) { s.canSignIn = f }

// Open opens or creates the database at path. The folder is created 0700 and
// the file, with any existing -wal and -shm, is kept 0600; new side files
// get the mode of the main file.
//
// Use one Store per process and file: SQLite's POSIX locks are per process,
// so a second handle in the same process can drop the first one's locks when
// it closes. Other processes may open the same file.
func Open(path string, now func() time.Time) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	q := url.Values{}
	// busy_timeout first, so the other pragmas also wait for a lock.
	for _, p := range []string{"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(1)"} {
		q.Add("_pragma", p)
	}
	dsn := (&url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath(), RawQuery: q.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Under load, callers queue here, in order, and not for SQLite's lock,
	// which gives up after the busy timeout. No method may ask for a second
	// connection while it holds one: that could wait forever.
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	s := &Store{db: db, now: now}
	// Creating a database and switching it to WAL can fail with SQLITE_BUSY
	// without the busy timeout applying, when several processes start at
	// once. Retry that error only.
	deadline := time.Now().Add(openRetry)
	for {
		err := s.migrate()
		if err == nil {
			return s, nil
		}
		if !isBusy(err) || time.Now().After(deadline) {
			db.Close()
			return nil, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

const (
	openRetry = 5 * time.Second
	maxConns  = 4
)

func isBusy(err error) bool {
	var c interface{ Code() int }
	if errors.As(err, &c) {
		// Primary codes: 5 = SQLITE_BUSY, 6 = SQLITE_LOCKED.
		if p := c.Code() & 0xff; p == 5 || p == 6 {
			return true
		}
	}
	return false
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) unix() int64 { return s.now().UTC().Unix() }

func fromUnix(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

// update runs fn in a transaction that takes the write lock at its start.
func (s *Store) update(fn func(c *sql.Conn) error) error { return s.run("BEGIN IMMEDIATE", fn) }

// view runs fn on one consistent snapshot.
func (s *Store) view(fn func(c *sql.Conn) error) error { return s.run("BEGIN", fn) }

func (s *Store) run(begin string, fn func(c *sql.Conn) error) (err error) {
	ctx := context.Background()
	c, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, begin); err != nil {
		return err
	}
	done := false
	defer func() {
		if !done { // fn panicked: release the write lock, let the panic go on
			c.ExecContext(ctx, "ROLLBACK")
		}
	}()
	err = fn(c)
	done = true
	if err != nil {
		c.ExecContext(ctx, "ROLLBACK")
		return err
	}
	if _, err = c.ExecContext(ctx, "COMMIT"); err != nil {
		c.ExecContext(ctx, "ROLLBACK")
	}
	return err
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// ValidID reports whether id can be the id of a group or project.
func ValidID(id string) bool { return idRe.MatchString(id) }

func checkID(kind, id string) error {
	if !ValidID(id) {
		return fmt.Errorf("invalid %s id %q: use 1-63 of a-z, 0-9, -", kind, id)
	}
	return nil
}

// ValidName reports whether name can name a group, project or token.
func ValidName(name string) bool {
	_, err := checkName(name)
	return err == nil
}

func checkName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return "", errors.New("invalid name")
	}
	return name, nil
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// exists reports whether the query returns a row.
func exists(c *sql.Conn, query string, args ...any) (bool, error) {
	var one int
	err := c.QueryRowContext(context.Background(), query, args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
