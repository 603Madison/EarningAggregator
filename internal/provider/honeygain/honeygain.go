// Package honeygain is the Honeygain driver. The client takes its login on the
// command line and has no proxy option, so which line it uses is decided by the
// per-connection network, not here.
package honeygain

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/603madison/earningaggregator/internal/engine"
	"github.com/603madison/earningaggregator/internal/provider"
	"github.com/603madison/earningaggregator/internal/store"
)

const (
	id = "honeygain"
	// The image is fully qualified: podman cannot resolve a short name
	// without a TTY.
	image       = "docker.io/honeygain/honeygain"
	memoryBytes = 256 << 20

	fieldEmail    = "email"
	fieldPassword = "password"
)

type driver struct{}

// New returns the Honeygain provider.
func New() provider.Provider { return driver{} }

func (driver) ID() string       { return id }
func (driver) Name() string     { return "Honeygain" }
func (driver) TermsURL() string { return "https://honeygain.com/terms-of-use" }

func (driver) Fields() []provider.Field {
	return []provider.Field{
		{Key: fieldEmail, Label: "Email"},
		{Key: fieldPassword, Label: "Password", Secret: true},
	}
}

// Container runs `honeygain -tou-accept -email E -pass P -device N`. -tou-accept
// is only passed after the owner has ticked the terms, which is checked here.
// The values go in as separate Args elements, never through a shell, and are
// not trimmed or otherwise changed.
func (driver) Container(acct store.Account, dev provider.DeviceSpec) (engine.ContainerSpec, error) {
	if acct.Provider != "" && acct.Provider != id {
		return engine.ContainerSpec{}, fmt.Errorf("honeygain: account is for provider %q", acct.Provider)
	}
	if err := store.ValidateDeviceName(dev.Name); err != nil {
		return engine.ContainerSpec{}, err
	}
	if dev.Slot < 1 || dev.Slot > store.MaxSlot {
		return engine.ContainerSpec{}, fmt.Errorf("honeygain: slot %d is outside 1..%d", dev.Slot, store.MaxSlot)
	}
	if acct.TermsAcceptedAt == nil {
		return engine.ContainerSpec{}, provider.ErrTermsNotAccepted
	}
	// Errors below name the key only; the values may be the owner's password.
	keys := [...]string{fieldEmail, fieldPassword}
	for _, k := range keys {
		if acct.Fields[k] == "" {
			return engine.ContainerSpec{}, fmt.Errorf("%w: %s", provider.ErrMissingField, k)
		}
	}
	for _, k := range keys {
		if !usableArg(acct.Fields[k]) {
			return engine.ContainerSpec{}, fmt.Errorf("%w: %s", provider.ErrInvalidField, k)
		}
	}
	return engine.ContainerSpec{
		Name:  "ea-" + id + "-" + strconv.Itoa(dev.Slot),
		Image: image,
		Args: []string{
			"-tou-accept",
			"-email", acct.Fields[fieldEmail],
			"-pass", acct.Fields[fieldPassword],
			"-device", dev.Name,
		},
		MemoryBytes: memoryBytes,
	}, nil
}

// Earnings is not supported yet: no earnings source is known to work from here.
// The Pi spike decides whether that changes.
func (driver) Earnings(context.Context, store.Account) (provider.Earnings, error) {
	return provider.Earnings{}, provider.ErrNotSupported
}

// usableArg reports whether s can be one command-line argument: valid UTF-8
// without a NUL byte. Spaces, quotes, a leading dash and unicode are fine.
func usableArg(s string) bool {
	return utf8.ValidString(s) && strings.IndexByte(s, 0) < 0
}
