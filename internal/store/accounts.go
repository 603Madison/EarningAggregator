package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Account is a provider login. Fields (for Honeygain: email, password) are
// sealed at rest and must never be sent back to the browser.
type Account struct {
	Provider string
	Fields   map[string]string
	// TermsAcceptedAt is when the owner ticked the provider's terms; nil until then.
	TermsAcceptedAt *time.Time
}

// SaveAccount seals fields and stores them for provider, replacing any earlier
// fields. A recorded terms acceptance is kept.
func (s *Store) SaveAccount(ctx context.Context, provider string, fields map[string]string) error {
	if err := validateProvider(provider); err != nil {
		return err
	}
	for k := range fields {
		if k == "" {
			return invalid("fields", "a field name is empty")
		}
	}
	plain, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	sealed, err := s.box.Seal(plain)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO accounts (provider, sealed_fields) VALUES (?, ?)
		ON CONFLICT (provider) DO UPDATE SET sealed_fields = excluded.sealed_fields`,
		provider, sealed); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// GetAccount returns the account for provider, or ErrNotFound when neither
// fields nor a terms acceptance were ever saved. It fails if the sealed fields
// cannot be opened (wrong key file or altered data).
func (s *Store) GetAccount(ctx context.Context, provider string) (Account, error) {
	if err := validateProvider(provider); err != nil {
		return Account{}, err
	}
	var (
		sealed []byte
		terms  sql.NullString
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT sealed_fields, terms_accepted_at FROM accounts WHERE provider = ?`, provider).Scan(&sealed, &terms)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, notFound("account")
	}
	if err != nil {
		return Account{}, fmt.Errorf("store: %w", err)
	}
	acc := Account{Provider: provider, Fields: map[string]string{}}
	if sealed != nil {
		plain, err := s.box.Open(sealed)
		if err != nil {
			return Account{}, fmt.Errorf("store: account %q: %w", provider, err)
		}
		if err := json.Unmarshal(plain, &acc.Fields); err != nil {
			return Account{}, fmt.Errorf("store: account %q: %w", provider, err)
		}
	}
	if terms.Valid {
		t, err := parseTime(terms.String)
		if err != nil {
			return Account{}, err
		}
		acc.TermsAcceptedAt = &t
	}
	return acc, nil
}

// AcceptTerms records that the owner accepted provider's terms at the given
// time. It works before credentials are saved.
func (s *Store) AcceptTerms(ctx context.Context, provider string, at time.Time) error {
	if err := validateProvider(provider); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO accounts (provider, terms_accepted_at) VALUES (?, ?)
		ON CONFLICT (provider) DO UPDATE SET terms_accepted_at = excluded.terms_accepted_at`,
		provider, formatTime(at)); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}
