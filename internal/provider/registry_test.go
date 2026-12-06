package provider_test

import (
	"context"
	"strings"
	"testing"

	"github.com/603madison/earningaggregator/internal/engine"
	"github.com/603madison/earningaggregator/internal/provider"
	"github.com/603madison/earningaggregator/internal/store"
)

// stub is the smallest Provider that satisfies the interface.
type stub struct{ id string }

func (s stub) ID() string               { return s.id }
func (s stub) Name() string             { return "Stub " + s.id }
func (s stub) TermsURL() string         { return "https://example.invalid/" + s.id }
func (s stub) Fields() []provider.Field { return nil }
func (s stub) Container(store.Account, provider.DeviceSpec) (engine.ContainerSpec, error) {
	return engine.ContainerSpec{}, nil
}
func (s stub) Earnings(context.Context, store.Account) (provider.Earnings, error) {
	return provider.Earnings{}, provider.ErrNotSupported
}

func ids(ps []provider.Provider) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.ID()
	}
	return out
}

func TestRegistry_AllIsSortedByID(t *testing.T) {
	r := provider.NewRegistry(stub{"zeta"}, stub{"alpha"}, stub{"mid"})
	got := strings.Join(ids(r.All()), ",")
	if got != "alpha,mid,zeta" {
		t.Fatalf("All() ids = %q, want alpha,mid,zeta", got)
	}
}

func TestRegistry_AllReturnsANewSlice(t *testing.T) {
	r := provider.NewRegistry(stub{"b"}, stub{"a"})
	first := r.All()
	first[0] = stub{"hijacked"}
	if got := strings.Join(ids(r.All()), ","); got != "a,b" {
		t.Fatalf("after mutating a returned slice, All() ids = %q, want a,b", got)
	}
}

func TestRegistry_Get(t *testing.T) {
	r := provider.NewRegistry(stub{"a"}, stub{"b"})
	p, ok := r.Get("b")
	if !ok || p.ID() != "b" {
		t.Fatalf("Get(b) = %v, %v; want the b provider", p, ok)
	}
	if p, ok := r.Get("nope"); ok || p != nil {
		t.Fatalf("Get(nope) = %v, %v; want nil, false", p, ok)
	}
}

func TestRegistry_Empty(t *testing.T) {
	r := provider.NewRegistry()
	if n := len(r.All()); n != 0 {
		t.Fatalf("All() of an empty registry has %d entries", n)
	}
	if _, ok := r.Get("a"); ok {
		t.Fatal("Get on an empty registry found a provider")
	}
}

func TestNewRegistry_PanicsOnBadProgramming(t *testing.T) {
	tests := []struct {
		name string
		ps   []provider.Provider
		want string
	}{
		{"empty ID", []provider.Provider{stub{""}}, "empty ID"},
		{"duplicate ID", []provider.Provider{stub{"a"}, stub{"b"}, stub{"a"}}, `duplicate ID "a"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				msg, _ := recover().(string)
				if !strings.Contains(msg, tt.want) {
					t.Fatalf("panic = %q, want it to contain %q", msg, tt.want)
				}
			}()
			provider.NewRegistry(tt.ps...)
		})
	}
}
