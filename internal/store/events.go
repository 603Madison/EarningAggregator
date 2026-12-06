package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
	"unicode/utf8"
)

const (
	// maxEvents is how many events are kept; older ones are pruned on insert.
	maxEvents = 1000
	// maxEventMessage caps one message so a runaway error cannot bloat the log.
	maxEventMessage = 1000
)

// Event is one line of the activity log.
type Event struct {
	ID    int64
	At    time.Time
	Level string
	// ConnectionID is nil for events about the service as a whole. It is not a
	// foreign key: events about a removed connection stay in the log.
	ConnectionID *int64
	Message      string
}

// AddEvent appends an event and prunes the log to the newest 1000. A message
// longer than 1000 bytes is cut at a character boundary.
func (s *Store) AddEvent(ctx context.Context, level string, connectionID *int64, message string) error {
	if level == "" {
		return invalid("level", "is required")
	}
	if len(message) > maxEventMessage {
		message = message[:maxEventMessage]
		for !utf8.ValidString(message) {
			message = message[:len(message)-1]
		}
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO events (at, level, connection_id, message) VALUES (?, ?, ?, ?)`,
			formatTime(time.Now()), level, connectionID, message); err != nil {
			return fmt.Errorf("store: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM events WHERE id NOT IN (SELECT id FROM events ORDER BY id DESC LIMIT ?)`, maxEvents); err != nil {
			return fmt.Errorf("store: %w", err)
		}
		return nil
	})
}

// RecentEvents returns up to limit events, newest first. A limit below 1 or
// above 1000 means 1000.
func (s *Store) RecentEvents(ctx context.Context, limit int) ([]Event, error) {
	if limit < 1 || limit > maxEvents {
		limit = maxEvents
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, at, level, connection_id, message FROM events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var (
			e    Event
			at   string
			conn sql.NullInt64
		)
		if err := rows.Scan(&e.ID, &at, &e.Level, &conn, &e.Message); err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
		if e.At, err = parseTime(at); err != nil {
			return nil, err
		}
		if conn.Valid {
			id := conn.Int64
			e.ConnectionID = &id
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	return out, nil
}
