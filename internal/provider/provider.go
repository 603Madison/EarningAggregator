// Package provider defines what the reconciler and the API need from an
// earning provider: how to describe it to the owner and how to build the
// container that runs its client. A driver turns a stored account into a
// ContainerSpec; it never starts anything itself.
package provider

import (
	"context"
	"errors"

	"github.com/603madison/earningaggregator/internal/engine"
	"github.com/603madison/earningaggregator/internal/store"
)

var (
	// ErrTermsNotAccepted means the owner has not ticked the provider's terms.
	// No client is ever started before that.
	ErrTermsNotAccepted = errors.New("provider terms not accepted")
	// ErrMissingField means a required account field is absent or empty. The
	// error text names the field's key after a colon.
	ErrMissingField = errors.New("missing account field")
	// ErrInvalidField means an account field's value cannot be passed to the
	// client as a command-line argument (a NUL byte, or not valid UTF-8). The
	// error text names the field's key, never its value.
	ErrInvalidField = errors.New("invalid account field")
	// ErrNotSupported means the provider has no way to report earnings.
	ErrNotSupported = errors.New("not supported")
)

// Field is one account field the owner fills in.
type Field struct {
	Key   string // key in store.Account.Fields
	Label string // shown to the owner
	// Secret fields are sealed at rest and never sent back to the browser.
	Secret bool
}

// DeviceSpec says how this provider's client appears: the device name shown on
// the provider's dashboard and the connection's slot (1..store.MaxSlot).
type DeviceSpec struct {
	Name string
	Slot int
}

// Earnings is what a provider reports, in US dollars.
type Earnings struct {
	TodayUSD, BalanceUSD float64
}

// Provider is one earning provider.
type Provider interface {
	// ID is the stable lowercase identifier, as stored in the database.
	ID() string
	// Name is the display name.
	Name() string
	// TermsURL is where the owner reads the provider's terms.
	TermsURL() string
	// Fields lists the account fields to collect. Each call returns a fresh
	// slice the caller may change.
	Fields() []Field
	// Container builds the container that runs the client for acct on dev. It
	// refuses, in order: a bad device name, a slot outside 1..store.MaxSlot,
	// terms not accepted (ErrTermsNotAccepted), a missing field
	// (ErrMissingField), an unusable value (ErrInvalidField). It leaves
	// Network, DNS and Labels empty: the reconciler sets them. The account
	// secrets travel in the spec's Args, so no error ever contains one.
	Container(acct store.Account, dev DeviceSpec) (engine.ContainerSpec, error)
	// Earnings reads the current earnings, or returns ErrNotSupported.
	Earnings(ctx context.Context, acct store.Account) (Earnings, error)
}
