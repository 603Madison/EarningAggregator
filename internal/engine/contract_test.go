package engine

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// The checks below hold for every Engine: the Docker client (against the sim)
// and the Fake must agree on these semantics, because the reconciler's tests
// run against the Fake and production runs against Docker.

type contractCheck struct {
	name string
	run  func(t *testing.T, e Engine)
}

var contractChecks = []contractCheck{
	{"networks", checkNetworks},
	{"lifecycle", checkContainerLifecycle},
	{"recreate", checkRecreate},
	{"sorted", checkListsAreSorted},
	{"bad", checkBadSpecs},
	{"logs", checkLogsOfAMissingContainer},
}

func TestContractDocker(t *testing.T) {
	for _, c := range contractChecks {
		t.Run(c.name, func(t *testing.T) {
			_, d := newSim(t, true)
			c.run(t, d)
		})
	}
}

func TestContractFake(t *testing.T) {
	for _, c := range contractChecks {
		t.Run(c.name, func(t *testing.T) { c.run(t, NewFake(nil)) })
	}
}

func checkNetworks(t *testing.T, e Engine) {
	ctx := context.Background()
	pfx := netip.MustParsePrefix
	if err := e.EnsureNetwork(ctx, NetworkSpec{Name: "n1", Subnet: pfx("172.30.1.0/24")}); err != nil {
		t.Fatal(err)
	}
	if err := e.EnsureNetwork(ctx, NetworkSpec{Name: "n1", Subnet: pfx("172.30.1.0/24")}); err != nil {
		t.Fatalf("same spec twice: %v", err)
	}
	if err := e.EnsureNetwork(ctx, NetworkSpec{Name: "n1", Subnet: pfx("172.30.1.9/24")}); err != nil {
		t.Fatalf("same subnet written with host bits: %v", err)
	}
	err := e.EnsureNetwork(ctx, NetworkSpec{Name: "n1", Subnet: pfx("172.30.2.0/24")})
	if err == nil {
		t.Fatal("different subnet: expected an error")
	}
	for _, want := range []string{"n1", "172.30.2.0/24", "172.30.1.0/24"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if got, err := e.ListNetworks(ctx); err != nil || !slices.Equal(got, []string{"n1"}) {
		t.Fatalf("ListNetworks = %v, %v", got, err)
	}
	if err := e.RemoveNetwork(ctx, "n1"); err != nil {
		t.Fatal(err)
	}
	if err := e.RemoveNetwork(ctx, "n1"); err != nil {
		t.Fatalf("removing a missing network: %v", err)
	}
	if got, err := e.ListNetworks(ctx); err != nil || len(got) != 0 {
		t.Fatalf("ListNetworks after remove = %v, %v", got, err)
	}
	// The subnet is free again.
	if err := e.EnsureNetwork(ctx, NetworkSpec{Name: "n1", Subnet: pfx("172.30.2.0/24")}); err != nil {
		t.Fatalf("recreate with the new subnet: %v", err)
	}
}

func onlyContainer(t *testing.T, e Engine) ContainerStatus {
	t.Helper()
	got, err := e.ListContainers(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("ListContainers = %+v, %v; want exactly one", got, err)
	}
	return got[0]
}

func checkContainerLifecycle(t *testing.T, e Engine) {
	ctx := context.Background()
	spec := testSpec()
	if err := e.EnsureContainer(ctx, spec); err != nil {
		t.Fatal(err)
	}
	st := onlyContainer(t, e)
	if st.Name != spec.Name || !st.Running || st.StartedAt.IsZero() {
		t.Fatalf("after ensure: %+v", st)
	}
	if st.Labels[LabelManaged] != "true" || st.Labels[LabelHash] != specHash(spec) || st.Labels["earnings.connection"] != "1" {
		t.Fatalf("labels = %v", st.Labels)
	}

	// The same spec again leaves a running container alone.
	if err := e.EnsureContainer(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if again := onlyContainer(t, e); !again.StartedAt.Equal(st.StartedAt) || !again.Running {
		t.Fatalf("a no-op ensure touched the container: %+v then %+v", st, again)
	}

	// Stop leaves it listed, not running; ensure starts it again.
	if err := e.StopContainer(ctx, spec.Name); err != nil {
		t.Fatal(err)
	}
	if stopped := onlyContainer(t, e); stopped.Running {
		t.Fatalf("still running after stop: %+v", stopped)
	}
	if err := e.EnsureContainer(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if restarted := onlyContainer(t, e); !restarted.Running || restarted.Labels[LabelHash] != specHash(spec) {
		t.Fatalf("not restarted with the same hash: %+v", restarted)
	}

	if err := e.RemoveContainer(ctx, spec.Name); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.ListContainers(ctx); len(got) != 0 {
		t.Fatalf("still listed after remove: %+v", got)
	}
	for _, f := range []func(context.Context, string) error{e.StopContainer, e.RemoveContainer} {
		if err := f(ctx, spec.Name); err != nil {
			t.Fatalf("missing container must be success: %v", err)
		}
	}
}

func checkRecreate(t *testing.T, e Engine) {
	ctx := context.Background()
	if err := e.EnsureContainer(ctx, testSpec()); err != nil {
		t.Fatal(err)
	}
	changed := testSpec()
	changed.Args = append(slices.Clone(changed.Args), "-extra")
	changed.MemoryBytes = 64 << 20
	if err := e.EnsureContainer(ctx, changed); err != nil {
		t.Fatal(err)
	}
	st := onlyContainer(t, e)
	if st.Labels[LabelHash] != specHash(changed) || specHash(changed) == specHash(testSpec()) {
		t.Fatalf("hash after changing the spec = %q", st.Labels[LabelHash])
	}
	if !st.Running {
		t.Fatalf("recreated container is not running: %+v", st)
	}
}

func checkListsAreSorted(t *testing.T, e Engine) {
	ctx := context.Background()
	for _, n := range []string{"c", "a", "b"} {
		sp := testSpec()
		sp.Name = "ctr-" + n
		if err := e.EnsureContainer(ctx, sp); err != nil {
			t.Fatal(err)
		}
		if err := e.EnsureNetwork(ctx, NetworkSpec{Name: "net-" + n, Subnet: netip.MustParsePrefix("172.30.1.0/24")}); err != nil {
			t.Fatal(err)
		}
	}
	cs, err := e.ListContainers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range cs {
		names = append(names, c.Name)
	}
	if !slices.Equal(names, []string{"ctr-a", "ctr-b", "ctr-c"}) {
		t.Errorf("containers = %v", names)
	}
	if ns, _ := e.ListNetworks(ctx); !slices.Equal(ns, []string{"net-a", "net-b", "net-c"}) {
		t.Errorf("networks = %v", ns)
	}
}

func checkBadSpecs(t *testing.T, e Engine) {
	ctx := context.Background()
	if err := e.EnsureContainer(ctx, ContainerSpec{Image: "x"}); err == nil {
		t.Error("a container without a name must be refused")
	}
	if err := e.EnsureContainer(ctx, ContainerSpec{Name: "x"}); err == nil {
		t.Error("a container without an image must be refused")
	}
	// An empty network means the default bridge, which would bypass the
	// per-connection routing.
	if err := e.EnsureContainer(ctx, ContainerSpec{Name: "x", Image: "y"}); err == nil || !strings.Contains(err.Error(), "network") {
		t.Errorf("a container without a network must be refused, got %v", err)
	}
	if got, _ := e.ListContainers(ctx); len(got) != 0 {
		t.Errorf("a refused spec created %+v", got)
	}
	if err := e.EnsureNetwork(ctx, NetworkSpec{Name: "x"}); err == nil {
		t.Error("a network without a subnet must be refused")
	}
	if err := e.EnsureNetwork(ctx, NetworkSpec{Subnet: netip.MustParsePrefix("10.0.0.0/24")}); err == nil {
		t.Error("a network without a name must be refused")
	}
	if err := e.EnsureNetwork(ctx, NetworkSpec{Name: "x", Subnet: netip.MustParsePrefix("fd00::/64")}); err == nil {
		t.Error("an IPv6 subnet must be refused")
	}
}

func checkLogsOfAMissingContainer(t *testing.T, e Engine) {
	ctx := context.Background()
	_, err := e.Logs(ctx, "ghost", 10)
	if err == nil || !strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("Logs of a missing container: err = %v, want one saying ghost was not found", err)
	}
	if err := e.EnsureContainer(ctx, testSpec()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Logs(ctx, testSpec().Name, 10); err != nil {
		t.Fatalf("Logs of an existing container: %v", err)
	}
	if err := e.RemoveContainer(ctx, testSpec().Name); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Logs(ctx, testSpec().Name, 10); err == nil {
		t.Fatal("Logs of a removed container must fail")
	}
}
