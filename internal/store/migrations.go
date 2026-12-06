package store

import (
	"context"
	"database/sql"
	"fmt"
)

// migrations are applied in order; the database's PRAGMA user_version is the
// number already applied. Only ever append: a released migration is never edited.
var migrations = []string{
	// 1: initial schema.
	`
CREATE TABLE connections (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	name             TEXT    NOT NULL UNIQUE COLLATE NOCASE,
	iface            TEXT    NOT NULL UNIQUE,
	enabled          INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
	gateway_override TEXT    NOT NULL DEFAULT '',
	slot             INTEGER NOT NULL UNIQUE CHECK (slot BETWEEN 1 AND 250),
	created_at       TEXT    NOT NULL
);

CREATE TABLE devices (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	connection_id INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
	provider      TEXT    NOT NULL,
	name          TEXT    NOT NULL,
	wanted        TEXT    NOT NULL CHECK (wanted IN ('running', 'paused')),
	UNIQUE (connection_id, provider)
);

CREATE TABLE accounts (
	provider          TEXT PRIMARY KEY,
	sealed_fields     BLOB,
	terms_accepted_at TEXT
);

-- connection_id is deliberately not a foreign key: the log outlives the
-- connection it talks about.
CREATE TABLE events (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	at            TEXT    NOT NULL,
	level         TEXT    NOT NULL,
	connection_id INTEGER,
	message       TEXT    NOT NULL
);

CREATE TABLE settings (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`,
}

// migrate brings the database up to date. A database written by a newer build
// is refused rather than guessed at.
func (s *Store) migrate(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var have int
		if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&have); err != nil {
			return fmt.Errorf("store: read schema version: %w", err)
		}
		if have > len(migrations) {
			return fmt.Errorf("store: database schema version %d is newer than this build supports (%d)", have, len(migrations))
		}
		for i := have; i < len(migrations); i++ {
			if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
				return fmt.Errorf("store: migration %d: %w", i+1, err)
			}
			// PRAGMA does not take bound parameters; the number is ours.
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
				return fmt.Errorf("store: migration %d: %w", i+1, err)
			}
		}
		return nil
	})
}
