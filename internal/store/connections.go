package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// MaxSlot is the highest connection slot. A slot fixes a connection's container
// subnet (10.89.<slot>.0/24) and routing table (100+slot).
const MaxSlot = 250

// Connection is one internet line the service runs devices over.
type Connection struct {
	ID      int64
	Name    string
	Iface   string
	Enabled bool
	// GatewayOverride is an IPv4 address for static setups; "" means follow
	// the interface's default route.
	GatewayOverride string
	Slot            int
	CreatedAt       time.Time
}

// ConnectionPatch changes the fields that are non-nil. The interface cannot be
// changed: remove the connection and add it again.
type ConnectionPatch struct {
	Name            *string
	Enabled         *bool
	GatewayOverride *string
}

const connColumns = `id, name, iface, enabled, gateway_override, slot, created_at`

type rowScanner interface{ Scan(dest ...any) error }

func scanConnection(r rowScanner) (Connection, error) {
	var (
		c       Connection
		enabled int
		created string
	)
	if err := r.Scan(&c.ID, &c.Name, &c.Iface, &enabled, &c.GatewayOverride, &c.Slot, &created); err != nil {
		return Connection{}, err
	}
	c.Enabled = enabled != 0
	var err error
	if c.CreatedAt, err = parseTime(created); err != nil {
		return Connection{}, err
	}
	return c, nil
}

// CreateConnection validates and saves a connection, giving it the lowest free
// slot in 1..250. A name or interface already in use is ErrConflict, as is a
// full slot table.
func (s *Store) CreateConnection(ctx context.Context, name, iface, gatewayOverride string) (Connection, error) {
	if err := validateConnName(name); err != nil {
		return Connection{}, err
	}
	if err := validateIface(iface); err != nil {
		return Connection{}, err
	}
	if err := validateGateway(gatewayOverride); err != nil {
		return Connection{}, err
	}
	var out Connection
	err := s.tx(ctx, func(tx *sql.Tx) error {
		slot, err := lowestFreeSlot(ctx, tx)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		res, err := tx.ExecContext(ctx,
			`INSERT INTO connections (name, iface, enabled, gateway_override, slot, created_at) VALUES (?, ?, 1, ?, ?, ?)`,
			name, iface, gatewayOverride, slot, formatTime(now))
		if err != nil {
			return conflictOr(err, "connection")
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("store: %w", err)
		}
		out, err = scanConnection(tx.QueryRowContext(ctx, `SELECT `+connColumns+` FROM connections WHERE id = ?`, id))
		return err
	})
	if err != nil {
		return Connection{}, err
	}
	return out, nil
}

// lowestFreeSlot returns the smallest slot in 1..MaxSlot no connection holds.
func lowestFreeSlot(ctx context.Context, tx *sql.Tx) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT slot FROM connections ORDER BY slot`)
	if err != nil {
		return 0, fmt.Errorf("store: %w", err)
	}
	defer rows.Close()
	next := 1
	for rows.Next() {
		var slot int
		if err := rows.Scan(&slot); err != nil {
			return 0, fmt.Errorf("store: %w", err)
		}
		if slot != next {
			break // a gap: next is free
		}
		next++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("store: %w", err)
	}
	if next > MaxSlot {
		return 0, conflict("all %d connection slots are in use", MaxSlot)
	}
	return next, nil
}

// conflictOr turns a UNIQUE violation into an ErrConflict that names the
// clashing field; any other error passes through wrapped.
func conflictOr(err error, what string) error {
	if col, ok := uniqueColumn(err); ok {
		switch col {
		case "connections.name":
			return conflict("a %s with that name already exists", what)
		case "connections.iface":
			return conflict("that interface is already used by another %s", what)
		}
		return conflict("%s already exists (%s)", what, col)
	}
	return fmt.Errorf("store: %w", err)
}

// ListConnections returns every connection in creation order.
func (s *Store) ListConnections(ctx context.Context) ([]Connection, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+connColumns+` FROM connections ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	defer rows.Close()
	var out []Connection
	for rows.Next() {
		c, err := scanConnection(rows)
		if err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	return out, nil
}

// UpdateConnection applies the patch and returns the connection as saved. A
// patch with any invalid field applies nothing.
func (s *Store) UpdateConnection(ctx context.Context, id int64, p ConnectionPatch) (Connection, error) {
	if p.Name != nil {
		if err := validateConnName(*p.Name); err != nil {
			return Connection{}, err
		}
	}
	if p.GatewayOverride != nil {
		if err := validateGateway(*p.GatewayOverride); err != nil {
			return Connection{}, err
		}
	}
	var out Connection
	err := s.tx(ctx, func(tx *sql.Tx) error {
		cur, err := scanConnection(tx.QueryRowContext(ctx, `SELECT `+connColumns+` FROM connections WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return notFound("connection")
		}
		if err != nil {
			return fmt.Errorf("store: %w", err)
		}
		if p.Name != nil {
			cur.Name = *p.Name
		}
		if p.Enabled != nil {
			cur.Enabled = *p.Enabled
		}
		if p.GatewayOverride != nil {
			cur.GatewayOverride = *p.GatewayOverride
		}
		enabled := 0
		if cur.Enabled {
			enabled = 1
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE connections SET name = ?, enabled = ?, gateway_override = ? WHERE id = ?`,
			cur.Name, enabled, cur.GatewayOverride, id); err != nil {
			return conflictOr(err, "connection")
		}
		out = cur
		return nil
	})
	if err != nil {
		return Connection{}, err
	}
	return out, nil
}

// DeleteConnection removes a connection and, by cascade, its devices.
func (s *Store) DeleteConnection(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM connections WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("store: %w", err)
	} else if n == 0 {
		return notFound("connection")
	}
	return nil
}
