package honeygain_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/603madison/earningaggregator/internal/provider"
	"github.com/603madison/earningaggregator/internal/provider/honeygain"
	"github.com/603madison/earningaggregator/internal/store"
)

var accepted = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

func account(email, pass string) store.Account {
	t := accepted
	return store.Account{
		Provider:        "honeygain",
		Fields:          map[string]string{"email": email, "password": pass},
		TermsAcceptedAt: &t,
	}
}

var dev = provider.DeviceSpec{Name: "pi-line1", Slot: 3}

func TestMetadata(t *testing.T) {
	p := honeygain.New()
	if p.ID() != "honeygain" || p.Name() != "Honeygain" || p.TermsURL() != "https://honeygain.com/terms-of-use" {
		t.Fatalf("got %q %q %q", p.ID(), p.Name(), p.TermsURL())
	}
}

func TestFields(t *testing.T) {
	p := honeygain.New()
	want := []provider.Field{
		{Key: "email", Label: "Email", Secret: false},
		{Key: "password", Label: "Password", Secret: true},
	}
	if got := p.Fields(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Fields() = %+v, want %+v", got, want)
	}
	// A caller scribbling on the result must not change what the next caller sees.
	f := p.Fields()
	f[0].Key = "hijacked"
	f[1].Secret = false
	if got := p.Fields(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Fields() after mutation = %+v, want %+v", got, want)
	}
}

func TestContainer_Spec(t *testing.T) {
	spec, err := honeygain.New().Container(account("me@example.com", "hunter2"), dev)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	if spec.Name != "ea-honeygain-3" {
		t.Errorf("Name = %q, want ea-honeygain-3", spec.Name)
	}
	if spec.Image != "docker.io/honeygain/honeygain" {
		t.Errorf("Image = %q, want the fully qualified docker.io/honeygain/honeygain", spec.Image)
	}
	wantArgs := []string{"-tou-accept", "-email", "me@example.com", "-pass", "hunter2", "-device", "pi-line1"}
	if !reflect.DeepEqual(spec.Args, wantArgs) {
		t.Errorf("Args = %q, want %q", spec.Args, wantArgs)
	}
	if spec.MemoryBytes != 256<<20 {
		t.Errorf("MemoryBytes = %d, want %d", spec.MemoryBytes, 256<<20)
	}
	// The reconciler owns these.
	if spec.Network != "" || spec.DNS != nil || spec.Labels != nil {
		t.Errorf("Network/DNS/Labels = %q/%v/%v, want all left empty", spec.Network, spec.DNS, spec.Labels)
	}
}

func TestContainer_NameFollowsSlot(t *testing.T) {
	for slot, want := range map[int]string{1: "ea-honeygain-1", 250: "ea-honeygain-250"} {
		spec, err := honeygain.New().Container(account("a@b.c", "p"), provider.DeviceSpec{Name: "d", Slot: slot})
		if err != nil {
			t.Fatalf("slot %d: %v", slot, err)
		}
		if spec.Name != want {
			t.Errorf("slot %d: Name = %q, want %q", slot, spec.Name, want)
		}
	}
}

func TestContainer_ValuesArriveAsOneUnchangedArgument(t *testing.T) {
	values := []string{
		`-p "a b" 'c'`,
		"-leading-dash",
		" leading and trailing space ",
		"pässwörd-日本語-🔑",
		`quote"and'apostrophe\backslash`,
		"semi;colon && $(sub) `tick` | pipe",
		"has\nnewline",
		"%s %d",
	}
	for _, v := range values {
		t.Run(v, func(t *testing.T) {
			// As the password.
			spec, err := honeygain.New().Container(account("me@example.com", v), dev)
			if err != nil {
				t.Fatalf("password %q: %v", v, err)
			}
			if len(spec.Args) != 7 || spec.Args[3] != "-pass" || spec.Args[4] != v {
				t.Fatalf("password %q: Args = %q", v, spec.Args)
			}
			// As the email, used exactly as given.
			spec, err = honeygain.New().Container(account(v, "pw"), dev)
			if err != nil {
				t.Fatalf("email %q: %v", v, err)
			}
			if len(spec.Args) != 7 || spec.Args[1] != "-email" || spec.Args[2] != v {
				t.Fatalf("email %q: Args = %q", v, spec.Args)
			}
		})
	}
}

func TestContainer_DoesNotChangeTheAccount(t *testing.T) {
	acct := account(" me@example.com ", " pw ")
	if _, err := honeygain.New().Container(acct, dev); err != nil {
		t.Fatal(err)
	}
	if acct.Fields["email"] != " me@example.com " || acct.Fields["password"] != " pw " || len(acct.Fields) != 2 {
		t.Fatalf("Fields changed: %q", acct.Fields)
	}
}

func TestContainer_TermsNotAccepted(t *testing.T) {
	acct := account("me@example.com", "pw")
	acct.TermsAcceptedAt = nil
	_, err := honeygain.New().Container(acct, dev)
	if !errors.Is(err, provider.ErrTermsNotAccepted) {
		t.Fatalf("err = %v, want ErrTermsNotAccepted", err)
	}
}

func TestContainer_MissingField(t *testing.T) {
	tests := []struct {
		name   string
		fields map[string]string
		key    string
	}{
		{"no email", map[string]string{"password": "pw"}, "email"},
		{"empty email", map[string]string{"email": "", "password": "pw"}, "email"},
		{"no password", map[string]string{"email": "a@b.c"}, "password"},
		{"empty password", map[string]string{"email": "a@b.c", "password": ""}, "password"},
		{"nil fields", nil, "email"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			acct := account("", "")
			acct.Fields = tt.fields
			_, err := honeygain.New().Container(acct, dev)
			if !errors.Is(err, provider.ErrMissingField) {
				t.Fatalf("err = %v, want ErrMissingField", err)
			}
			if !strings.Contains(err.Error(), tt.key) {
				t.Fatalf("err = %q, want it to name the field %q", err, tt.key)
			}
		})
	}
}

func TestContainer_InvalidFieldValue(t *testing.T) {
	tests := []struct {
		name        string
		email, pass string
		key         string
	}{
		{"NUL in email", "a\x00b@c.d", "pw", "email"},
		{"NUL in password", "a@b.c", "pw\x00x", "password"},
		{"bad UTF-8 in email", "a\xff@b.c", "pw", "email"},
		{"bad UTF-8 in password", "a@b.c", "p\xc3\x28w", "password"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := honeygain.New().Container(account(tt.email, tt.pass), dev)
			if !errors.Is(err, provider.ErrInvalidField) {
				t.Fatalf("err = %v, want ErrInvalidField", err)
			}
			if want := provider.ErrInvalidField.Error() + ": " + tt.key; err.Error() != want {
				t.Fatalf("err = %q, want exactly %q (the key, never the value)", err, want)
			}
		})
	}
}

func TestContainer_DeviceName(t *testing.T) {
	for _, name := range []string{"", "has space", "ünï", "-dash", strings.Repeat("a", 33), "new\nline"} {
		_, err := honeygain.New().Container(account("a@b.c", "pw"), provider.DeviceSpec{Name: name, Slot: 1})
		var inv *store.InvalidError
		if !errors.As(err, &inv) || !errors.Is(err, store.ErrInvalid) {
			t.Fatalf("name %q: err = %v, want the store's *InvalidError", name, err)
		}
		if inv.Field != "name" {
			t.Errorf("name %q: Field = %q, want name", name, inv.Field)
		}
	}
	// The same rule the store applies, not a copy that can drift.
	for _, name := range []string{"a", "pi-line1", "Pi.line_2", strings.Repeat("a", 32)} {
		if err := store.ValidateDeviceName(name); err != nil {
			t.Fatalf("store.ValidateDeviceName(%q) = %v", name, err)
		}
		if _, err := honeygain.New().Container(account("a@b.c", "pw"), provider.DeviceSpec{Name: name, Slot: 1}); err != nil {
			t.Errorf("name %q refused: %v", name, err)
		}
	}
}

func TestContainer_Slot(t *testing.T) {
	for _, slot := range []int{-1, 0, 251, 1000} {
		_, err := honeygain.New().Container(account("a@b.c", "pw"), provider.DeviceSpec{Name: "d", Slot: slot})
		if err == nil {
			t.Errorf("slot %d accepted, want an error", slot)
		}
	}
}

func TestContainer_AccountOfAnotherProvider(t *testing.T) {
	acct := account("a@b.c", "pw")
	acct.Provider = "other"
	if _, err := honeygain.New().Container(acct, dev); err == nil {
		t.Fatal("an account for another provider was accepted")
	}
	acct.Provider = ""
	if _, err := honeygain.New().Container(acct, dev); err != nil {
		t.Fatalf("an account with no provider set was refused: %v", err)
	}
}

// The gates run in a fixed order: device name, slot, terms, missing fields,
// invalid values. Each case fails on several gates at once; the error must be
// the earliest one.
func TestContainer_GateOrder(t *testing.T) {
	bad := func() store.Account { // no terms, no email, NUL password
		a := account("", "pw\x00")
		a.TermsAcceptedAt = nil
		return a
	}
	p := honeygain.New()

	_, err := p.Container(bad(), provider.DeviceSpec{Name: "bad name", Slot: 0})
	if !errors.Is(err, store.ErrInvalid) {
		t.Errorf("name and slot and terms bad: err = %v, want the device name error", err)
	}

	_, err = p.Container(bad(), provider.DeviceSpec{Name: "ok", Slot: 0})
	if err == nil || errors.Is(err, store.ErrInvalid) || errors.Is(err, provider.ErrTermsNotAccepted) {
		t.Errorf("slot and terms bad: err = %v, want the slot error", err)
	}

	_, err = p.Container(bad(), dev)
	if !errors.Is(err, provider.ErrTermsNotAccepted) {
		t.Errorf("terms and fields bad: err = %v, want ErrTermsNotAccepted", err)
	}

	acct := bad()
	t0 := accepted
	acct.TermsAcceptedAt = &t0
	_, err = p.Container(acct, dev)
	if !errors.Is(err, provider.ErrMissingField) {
		t.Errorf("missing email and NUL password: err = %v, want ErrMissingField", err)
	}

	acct.Fields["email"] = "a@b.c"
	_, err = p.Container(acct, dev)
	if !errors.Is(err, provider.ErrInvalidField) {
		t.Errorf("NUL password: err = %v, want ErrInvalidField", err)
	}
}

// The password travels in Args, so no failing path may let it into an error
// message (the API and the logs print them).
func TestContainer_NoErrorContainsThePassword(t *testing.T) {
	const pw = "S3CRET-pass-9f2b"
	const email = "someone-9f2b@example.com"
	t0 := accepted
	mk := func(mut func(*store.Account)) store.Account {
		a := store.Account{
			Provider:        "honeygain",
			Fields:          map[string]string{"email": email, "password": pw},
			TermsAcceptedAt: &t0,
		}
		mut(&a)
		return a
	}
	tests := []struct {
		name string
		acct store.Account
		dev  provider.DeviceSpec
	}{
		{"bad device name", mk(func(*store.Account) {}), provider.DeviceSpec{Name: "bad name", Slot: 1}},
		{"empty device name", mk(func(*store.Account) {}), provider.DeviceSpec{Name: "", Slot: 1}},
		{"slot too low", mk(func(*store.Account) {}), provider.DeviceSpec{Name: "d", Slot: 0}},
		{"slot too high", mk(func(*store.Account) {}), provider.DeviceSpec{Name: "d", Slot: 251}},
		{"terms not accepted", mk(func(a *store.Account) { a.TermsAcceptedAt = nil }), dev},
		{"other provider", mk(func(a *store.Account) { a.Provider = "other" }), dev},
		{"missing email", mk(func(a *store.Account) { delete(a.Fields, "email") }), dev},
		{"empty email", mk(func(a *store.Account) { a.Fields["email"] = "" }), dev},
		{"missing password", mk(func(a *store.Account) { delete(a.Fields, "password") }), dev},
		{"NUL in email", mk(func(a *store.Account) { a.Fields["email"] = "a\x00" + email }), dev},
		{"bad UTF-8 in email", mk(func(a *store.Account) { a.Fields["email"] = "a\xff" + email }), dev},
		{"NUL in password", mk(func(a *store.Account) { a.Fields["password"] = pw + "\x00" }), dev},
		{"bad UTF-8 in password", mk(func(a *store.Account) { a.Fields["password"] = pw + "\xff" }), dev},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := honeygain.New().Container(tt.acct, tt.dev)
			if err == nil {
				t.Fatal("want an error")
			}
			if strings.Contains(err.Error(), pw) || strings.Contains(err.Error(), "9f2b") {
				t.Fatalf("error leaks a secret: %q", err)
			}
		})
	}
}

func TestEarnings_NotSupported(t *testing.T) {
	got, err := honeygain.New().Earnings(context.Background(), account("a@b.c", "pw"))
	if !errors.Is(err, provider.ErrNotSupported) {
		t.Fatalf("err = %v, want ErrNotSupported", err)
	}
	if got != (provider.Earnings{}) {
		t.Fatalf("Earnings = %+v, want zero", got)
	}
}
