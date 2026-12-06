package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Wanted is the state the owner wants a device in.
type Wanted string

const (
	WantedRunning Wanted = "running"
	WantedPaused  Wanted = "paused"
)

// Device is one (connection, provider) client.
type Device struct {
	ID           int64
	ConnectionID int64
	Provider     string
	Name         string
	Wanted       Wanted
}

// UpsertDevice creates the device for (connID, provider) or updates its name
// and wanted state. The name is what the provider's dashboard shows, and it
// reaches the client as one command-line argument, so it is strictly checked.
func (s *Store) UpsertDevice(ctx context.Context, connID int64, provider, name string, w Wanted) (Device, error) {
	if err := validateProvider(provider); err != nil {
		return Device{}, err
	}
	if err := validateDeviceName(name); err != nil {
		return Device{}, err
	}
	if w != WantedRunning && w != WantedPaused {
		return Device{}, invalid("wanted", `must be "running" or "paused"`)
	}
	var out Device
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM connections WHERE id = ?`, connID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound("connection")
		}
		if err != nil {
			return fmt.Errorf("store: %w", err)
		}
		err = tx.QueryRowContext(ctx, `
			INSERT INTO devices (connection_id, provider, name, wanted) VALUES (?, ?, ?, ?)
			ON CONFLICT (connection_id, provider) DO UPDATE SET name = excluded.name, wanted = excluded.wanted
			RETURNING id, connection_id, provider, name, wanted`,
			connID, provider, name, string(w)).
			Scan(&out.ID, &out.ConnectionID, &out.Provider, &out.Name, &out.Wanted)
		if err != nil {
			return fmt.Errorf("store: %w", err)
		}
		return nil
	})
	if err != nil {
		return Device{}, err
	}
	return out, nil
}

// ListDevices returns every device, ordered by connection then provider.
func (s *Store) ListDevices(ctx context.Context) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, connection_id, provider, name, wanted FROM devices ORDER BY connection_id, provider`)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.ID, &d.ConnectionID, &d.Provider, &d.Name, &d.Wanted); err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	return out, nil
}

// DeleteDevice removes the device for (connID, provider).
func (s *Store) DeleteDevice(ctx context.Context, connID int64, provider string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM devices WHERE connection_id = ? AND provider = ?`, connID, provider)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("store: %w", err)
	} else if n == 0 {
		return notFound("device")
	}
	return nil
}
