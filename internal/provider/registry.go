package provider

import (
	"fmt"
	"sort"
)

// Registry holds the providers the app knows, by ID. It is read-only after
// NewRegistry, so it is safe for concurrent use.
type Registry struct {
	byID map[string]Provider
}

// NewRegistry builds a registry. An empty or duplicate ID is a programming
// error found at startup, so it panics.
func NewRegistry(ps ...Provider) *Registry {
	r := &Registry{byID: make(map[string]Provider, len(ps))}
	for _, p := range ps {
		id := p.ID()
		if id == "" {
			panic("provider: registering a provider with an empty ID")
		}
		if _, dup := r.byID[id]; dup {
			panic(fmt.Sprintf("provider: duplicate ID %q", id))
		}
		r.byID[id] = p
	}
	return r
}

// Get returns the provider with the given ID.
func (r *Registry) Get(id string) (Provider, bool) {
	p, ok := r.byID[id]
	return p, ok
}

// All returns every provider, sorted by ID, in a new slice.
func (r *Registry) All() []Provider {
	out := make([]Provider, 0, len(r.byID))
	for _, p := range r.byID {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out
}
