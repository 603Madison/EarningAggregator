package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
)

const (
	// KeyIPCheckURL is the setting holding the public-IP echo URL.
	KeyIPCheckURL = "ipcheck.url"
	// DefaultIPCheckURL is used until the owner sets another.
	DefaultIPCheckURL = "https://api.ipify.org"
)

// GetSetting returns the value for key and whether it was set.
func (s *Store) GetSetting(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store: %w", err)
	}
	return v, true, nil
}

// SetSetting saves a value. The IP-check URL must be an absolute http or https
// URL, because the service makes outbound requests to it; an empty value for it
// means "use the default".
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	if !settingKeyRE.MatchString(key) {
		return invalid("key", "use 1 to 64 lowercase letters, digits, dots, dashes or underscores")
	}
	if key == KeyIPCheckURL && value != "" {
		u, err := url.Parse(value)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return invalid("value", "must be an http or https URL")
		}
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// IPCheckURL returns the configured IP-echo URL, or the default when none is
// set or the setting cannot be read.
func (s *Store) IPCheckURL(ctx context.Context) string {
	if v, ok, err := s.GetSetting(ctx, KeyIPCheckURL); err == nil && ok && v != "" {
		return v
	}
	return DefaultIPCheckURL
}
