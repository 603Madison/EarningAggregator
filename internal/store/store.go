// Package store keeps the service's wanted state in SQLite: connections,
// devices, provider accounts (sealed), the activity log and settings.
//
// Every value that later reaches a command line, a container name or a
// container argument is validated here, so no caller can skip it.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/603madison/earningaggregator/internal/secrets"
)

// Sentinel errors. Callers test them with errors.Is.
var (
	// ErrInvalid means an input failed validation. The concrete error is an
	// *InvalidError, which names the offending field.
	ErrInvalid = errors.New("invalid input")
	// ErrConflict means the change would duplicate a name or interface, or no
	// free slot is left.
	ErrConflict = errors.New("conflict")
	// ErrNotFound means the named row does not exist.
	ErrNotFound = errors.New("not found")
)

// InvalidError is the error behind ErrInvalid. Field uses the API's JSON
// names ("name", "iface", "gatewayOverride", ...).
type InvalidError struct {
	Field  string
	Reason string
}

func (e *InvalidError) Error() string { return e.Field + ": " + e.Reason }

// Is makes errors.Is(err, ErrInvalid) true.
func (e *InvalidError) Is(target error) bool { return target == ErrInvalid }

func invalid(field, reason string) error { return &InvalidError{Field: field, Reason: reason} }

// conflictError wraps ErrConflict with a message fit to show the owner.
type conflictError struct{ msg string }

func (e *conflictError) Error() string        { return e.msg }
func (e *conflictError) Is(target error) bool { return target == ErrConflict }

func conflict(format string, args ...any) error {
	return &conflictError{msg: fmt.Sprintf(format, args...)}
}

// notFoundError wraps ErrNotFound with the thing that was missing.
type notFoundError struct{ what string }

func (e *notFoundError) Error() string        { return e.what + " not found" }
func (e *notFoundError) Is(target error) bool { return target == ErrNotFound }

func notFound(what string) error { return &notFoundError{what: what} }

// The anchors matter: Go's $ without (?m) matches only at the very end, so a
// trailing newline does not slip through.
var (
	connNameRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,31}$`)
	ifaceRE      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,14}$`)
	deviceNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)
	providerRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	settingKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

func validateConnName(s string) error {
	if !connNameRE.MatchString(s) {
		return invalid("name", "use 1 to 32 letters, digits, spaces, dots, dashes or underscores, starting with a letter or digit")
	}
	return nil
}

func validateIface(s string) error {
	if !ifaceRE.MatchString(s) {
		return invalid("iface", "use 1 to 15 letters, digits, dots, dashes or underscores, not starting with a dot or dash")
	}
	return nil
}

// ValidateDeviceName checks a provider device name. It reaches the provider
// client as one command-line argument and shows on the provider's dashboard, so
// it is strictly checked; providers call this same rule. The error is an
// *InvalidError naming the field "name".
func ValidateDeviceName(s string) error {
	if !deviceNameRE.MatchString(s) {
		return invalid("name", "use 1 to 32 letters, digits, dots, dashes or underscores, starting with a letter or digit; no spaces")
	}
	return nil
}

func validateProvider(s string) error {
	if !providerRE.MatchString(s) {
		return invalid("provider", "use 1 to 32 lowercase letters, digits, dashes or underscores")
	}
	return nil
}

// validateGateway accepts "" (no override) or one routable-looking IPv4 address.
func validateGateway(s string) error {
	if s == "" {
		return nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() || a.IsUnspecified() || a.IsMulticast() || a.IsLoopback() {
		return invalid("gatewayOverride", "must be empty or an IPv4 address such as 192.168.1.1")
	}
	return nil
}

// Store is the SQLite-backed state. It is safe for concurrent use.
type Store struct {
	db  *sql.DB
	box *secrets.Box
}

// Open opens (creating if needed) the database at path and migrates it. box
// seals provider account fields.
func Open(path string, box *secrets.Box) (*Store, error) {
	if box == nil {
		return nil, errors.New("store: a secrets box is required")
	}
	// Create the file 0600 before SQLite sees it. SQLite gives the -wal and -shm
	// sidecars the main file's mode, so creating it here (instead of chmod after
	// the fact) keeps all three owner-only from the first byte written.
	if err := restrictFiles(path); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	// Pragmas in the DSN apply to every connection the pool opens, which is
	// what makes foreign_keys (a per-connection setting) reliable.
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	// One connection serialises every statement, which keeps the read-then-write
	// steps (lowest free slot, upserts) race-free without retry loops. The data
	// set is tiny and the service light, so there is nothing to gain from more.
	db.SetMaxOpenConns(1)
	s := &Store{db: db, box: box}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// restrictFiles makes the database file (creating it empty if missing) and any
// WAL sidecar already on disk readable by the owner only. A database or a crash
// leftover from an older build may carry looser modes, so existing files are
// tightened rather than trusted.
func restrictFiles(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Close closes the database, checkpointing the write-ahead log.
func (s *Store) Close() error { return s.db.Close() }

// tx runs fn in a transaction, committing when fn returns nil.
func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// uniqueColumn reports the "table.column" of a UNIQUE or PRIMARY KEY violation.
func uniqueColumn(err error) (string, bool) {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return "", false
	}
	if c := se.Code(); c != sqlite3.SQLITE_CONSTRAINT_UNIQUE && c != sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY {
		return "", false
	}
	// "constraint failed: UNIQUE constraint failed: connections.name (2067)"
	msg := se.Error()
	if i := strings.Index(msg, "constraint failed: "); i >= 0 {
		msg = msg[i+len("constraint failed: "):]
	}
	if i := strings.Index(msg, "failed: "); i >= 0 {
		msg = msg[i+len("failed: "):]
	}
	if i := strings.Index(msg, " ("); i >= 0 {
		msg = msg[:i]
	}
	return msg, true
}

// timeText is how timestamps are stored: UTC, sortable, with sub-second detail.
const timeText = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeText) }

func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("store: bad stored time %q: %w", s, err)
	}
	return t, nil
}
