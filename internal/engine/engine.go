// Package engine talks to a container engine over its unix socket. The client
// (Docker) speaks the Docker-compatible API that rootful Podman provides, with
// a few Podman-only calls where that API falls short. It has not been tested
// against a real engine yet. Fake is an in-memory stand-in for tests.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

// Labels set on everything the service creates. earnings.managed marks what
// the service owns; earnings.hash is the hash of the spec a container was
// created from, so a changed spec is noticed and the container recreated.
const (
	LabelManaged = "earnings.managed"
	LabelHash    = "earnings.hash"
)

// NetworkSpec is a per-connection bridge network. It is IPv4 only and its DNS
// is always off: a host-side forwarder would send lookups out the wrong line,
// so containers get their resolvers directly.
type NetworkSpec struct {
	Name   string
	Subnet netip.Prefix
}

// ContainerSpec is one provider container. Name, Image and Network are
// required (an empty Network would mean the default bridge, which bypasses the
// per-connection routing). Args is passed to the container as-is, one argument
// per element, and may hold the provider password: it is never logged and never
// put in an error.
type ContainerSpec struct {
	Name        string
	Image       string
	Args        []string
	Network     string
	DNS         []netip.Addr
	Labels      map[string]string
	MemoryBytes int64
}

// ContainerStatus is what the engine reports about a managed container.
// StartedAt is the zero time if it never started.
type ContainerStatus struct {
	Name      string
	Running   bool
	StartedAt time.Time
	ExitCode  int
	Labels    map[string]string
}

// Engine is the part of the container engine the reconciler uses.
type Engine interface {
	// EnsureNetwork creates the network if it is missing and labels it
	// earnings.managed=true. It is an error if the network exists with a
	// different subnet; an existing network is never changed.
	EnsureNetwork(ctx context.Context, spec NetworkSpec) error
	// RemoveNetwork removes a network; a missing one is success.
	RemoveNetwork(ctx context.Context, name string) error
	// EnsureContainer creates the container if it is missing and starts it
	// if it is not running. A container this service created (label
	// earnings.managed=true) whose earnings.hash label differs from the
	// spec's is recreated. A container with that name that is not managed
	// is an error and is left untouched.
	EnsureContainer(ctx context.Context, spec ContainerSpec) error
	// StopContainer stops a container; a missing one is success.
	StopContainer(ctx context.Context, name string) error
	// RemoveContainer removes a container, running or not; a missing one is
	// success.
	RemoveContainer(ctx context.Context, name string) error
	// ListContainers returns the containers labelled earnings.managed=true,
	// sorted by name.
	ListContainers(ctx context.Context) ([]ContainerStatus, error)
	// ListNetworks returns the names of the networks labelled
	// earnings.managed=true, sorted.
	ListNetworks(ctx context.Context) ([]string, error)
	// Logs returns the last tail lines (all if tail <= 0) of the
	// container's stdout and stderr, in order.
	Logs(ctx context.Context, name string, tail int) (string, error)
	// PullImage pulls an image and waits for it to finish.
	PullImage(ctx context.Context, ref string) error
}

// specHash is the hex sha256 of the spec's JSON encoding. Go writes map keys
// in sorted order, so the same spec always gives the same hash. The managed and
// hash labels are added after hashing and are not part of it.
func specHash(spec ContainerSpec) string {
	// nil and empty collections encode differently; treat them alike so a spec
	// that was read back from storage does not look changed.
	if spec.Args == nil {
		spec.Args = []string{}
	}
	if spec.DNS == nil {
		spec.DNS = []netip.Addr{}
	}
	if spec.Labels == nil {
		spec.Labels = map[string]string{}
	}
	b, _ := json.Marshal(spec) // only strings, numbers and text-marshalling addresses: cannot fail
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// managedLabels returns the spec's labels plus the two the service owns.
func managedLabels(spec ContainerSpec) map[string]string {
	labels := make(map[string]string, len(spec.Labels)+2)
	for k, v := range spec.Labels {
		labels[k] = v
	}
	labels[LabelManaged] = "true"
	labels[LabelHash] = specHash(spec)
	return labels
}

func validateNetwork(spec NetworkSpec) error {
	switch {
	case spec.Name == "":
		return errors.New("engine: network name is empty")
	case !spec.Subnet.IsValid() || !spec.Subnet.Addr().Is4():
		return fmt.Errorf("engine: network %s: subnet %q is not an IPv4 prefix", spec.Name, spec.Subnet)
	}
	return nil
}

func validateContainer(spec ContainerSpec) error {
	switch {
	case spec.Name == "":
		return errors.New("engine: container name is empty")
	case spec.Image == "":
		return fmt.Errorf("engine: container %s: image is empty", spec.Name)
	case spec.Network == "":
		// An empty network is the default bridge, which would let the
		// container bypass the per-connection routing.
		return fmt.Errorf("engine: container %s: network is empty", spec.Name)
	}
	return nil
}

// sameSubnet reports whether have (as the engine wrote it) is the wanted
// subnet; host bits are ignored.
func sameSubnet(want netip.Prefix, have string) bool {
	p, err := netip.ParsePrefix(have)
	return err == nil && p.Masked() == want.Masked()
}

func subnetConflict(name string, want netip.Prefix, found []string) error {
	return fmt.Errorf("engine: network %s already exists with subnet %s, wanted %s", name, strings.Join(found, ", "), want)
}
