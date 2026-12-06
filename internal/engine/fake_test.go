package engine

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestFakeLogsExactlyTheVerbsWithNoArgs(t *testing.T) {
	var logged []string
	f := NewFake(func(s string) { logged = append(logged, s) })
	ctx := context.Background()
	const secret = "hunter2-S3CR3T"
	spec := testSpec()
	spec.Args = append(spec.Args, "-pass", secret)

	_ = f.EnsureNetwork(ctx, NetworkSpec{Name: "n1", Subnet: netip.MustParsePrefix("172.30.1.0/24")})
	_ = f.EnsureContainer(ctx, spec)
	// A changed spec recreates inside the one call: still a single log line.
	spec.Image = "honeygain/honeygain:2.0"
	_ = f.EnsureContainer(ctx, spec)
	_ = f.StopContainer(ctx, spec.Name)
	_ = f.RemoveContainer(ctx, spec.Name)
	_ = f.RemoveNetwork(ctx, "n1")
	// Reads and pulls are not logged.
	_, _ = f.ListContainers(ctx)
	_, _ = f.ListNetworks(ctx)
	_, _ = f.Logs(ctx, "x", 5)
	_ = f.PullImage(ctx, "img")

	want := []string{
		"ensure-network n1",
		"ensure-container earn-1-hg",
		"ensure-container earn-1-hg",
		"stop earn-1-hg",
		"remove-container earn-1-hg",
		"remove-network n1",
	}
	if !slices.Equal(logged, want) {
		t.Fatalf("log = %q\nwant  %q", logged, want)
	}
	if strings.Contains(strings.Join(logged, "\n"), secret) || strings.Contains(strings.Join(f.Calls(), "\n"), secret) {
		t.Fatal("the secret reached the log or the recorded calls")
	}
}

func TestFakeNilLogIsFine(t *testing.T) {
	f := NewFake(nil)
	if err := f.EnsureContainer(context.Background(), testSpec()); err != nil {
		t.Fatal(err)
	}
}

func TestFakeContainersShowsWhatExistsAndSetRunningFlipsIt(t *testing.T) {
	f := NewFake(nil)
	ctx := context.Background()
	if len(f.Containers()) != 0 || len(f.Networks()) != 0 {
		t.Fatal("a new Fake is not empty")
	}
	spec := testSpec()
	if err := f.EnsureContainer(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if err := f.EnsureNetwork(ctx, NetworkSpec{Name: "n1", Subnet: netip.MustParsePrefix("172.30.1.0/24")}); err != nil {
		t.Fatal(err)
	}
	got := f.Containers()
	if len(got) != 1 || got[0].Name != spec.Name || !got[0].Running || !slices.Equal(got[0].Spec.Args, spec.Args) {
		t.Fatalf("Containers = %+v", got)
	}
	if nets := f.Networks(); len(nets) != 1 || nets[0].Name != "n1" || nets[0].Subnet.String() != "172.30.1.0/24" {
		t.Fatalf("Networks = %+v", nets)
	}

	f.SetRunning(spec.Name, false)
	if c := f.Containers()[0]; c.Running {
		t.Fatal("SetRunning(false) did not stop it")
	}
	if st, _ := f.ListContainers(ctx); st[0].Running {
		t.Fatal("ListContainers still reports it running")
	}
	// Ensure with the same spec starts it again rather than recreating it.
	if err := f.EnsureContainer(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if c := f.Containers()[0]; !c.Running {
		t.Fatal("EnsureContainer did not start the stopped container")
	}
	f.SetRunning(spec.Name, false)
	f.SetRunning(spec.Name, true)
	if st, _ := f.ListContainers(ctx); !st[0].Running || st[0].StartedAt.IsZero() {
		t.Fatalf("SetRunning(true): %+v", st[0])
	}
	f.SetRunning("ghost", true) // unknown names are ignored
	if len(f.Containers()) != 1 {
		t.Fatal("SetRunning created a container")
	}
}

func TestFakeReadAccessReturnsCopies(t *testing.T) {
	f := NewFake(nil)
	spec := testSpec()
	if err := f.EnsureContainer(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	spec.Args[0] = "mutated by the caller"
	got := f.Containers()
	if got[0].Spec.Args[0] != "-tou-accept" {
		t.Fatal("the Fake kept the caller's slice")
	}
	got[0].Spec.Args[0] = "mutated by the reader"
	got[0].Spec.Labels["x"] = "y"
	if again := f.Containers(); again[0].Spec.Args[0] != "-tou-accept" || again[0].Spec.Labels["x"] != "" {
		t.Fatal("Containers handed out internal state")
	}
	st, _ := f.ListContainers(context.Background())
	st[0].Labels["x"] = "y"
	if again, _ := f.ListContainers(context.Background()); again[0].Labels["x"] != "" {
		t.Fatal("ListContainers handed out internal state")
	}
}

func TestFakeFailNextFailsOnlyTheNextCallToThatMethod(t *testing.T) {
	var logged []string
	f := NewFake(func(s string) { logged = append(logged, s) })
	ctx := context.Background()
	boom := errors.New("boom")

	f.FailNext("EnsureContainer", boom)
	if err := f.StopContainer(ctx, "x"); err != nil {
		t.Fatalf("another method failed: %v", err)
	}
	if err := f.EnsureContainer(ctx, testSpec()); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if len(f.Containers()) != 0 {
		t.Fatal("a failed call changed state")
	}
	if err := f.EnsureContainer(ctx, testSpec()); err != nil {
		t.Fatalf("second call should work: %v", err)
	}
	if len(f.Containers()) != 1 {
		t.Fatal("second call did not create")
	}
	// The attempt is logged even though it failed, like the real call.
	if got := strings.Count(strings.Join(logged, "\n"), "ensure-container earn-1-hg"); got != 2 {
		t.Fatalf("log = %q", logged)
	}

	for method, call := range map[string]func() error{
		"EnsureNetwork": func() error {
			return f.EnsureNetwork(ctx, NetworkSpec{Name: "n", Subnet: netip.MustParsePrefix("10.0.0.0/24")})
		},
		"RemoveNetwork":   func() error { return f.RemoveNetwork(ctx, "n") },
		"StopContainer":   func() error { return f.StopContainer(ctx, "x") },
		"RemoveContainer": func() error { return f.RemoveContainer(ctx, "x") },
		"ListContainers":  func() error { _, err := f.ListContainers(ctx); return err },
		"ListNetworks":    func() error { _, err := f.ListNetworks(ctx); return err },
		"Logs":            func() error { _, err := f.Logs(ctx, "x", 1); return err },
		"PullImage":       func() error { return f.PullImage(ctx, "img") },
	} {
		f.FailNext(method, boom)
		if err := call(); !errors.Is(err, boom) {
			t.Errorf("%s: err = %v, want boom", method, err)
		}
		if err := call(); errors.Is(err, boom) {
			t.Errorf("%s: failed twice", method)
		}
	}
}

func TestFakeLogsAndPullAreRecorded(t *testing.T) {
	f := NewFake(nil)
	ctx := context.Background()
	spec := testSpec()
	spec.Name = "c1"
	if err := f.EnsureContainer(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if out, err := f.Logs(ctx, "c1", 20); err != nil || out != "" {
		t.Fatalf("Logs with nothing set = %q, %v", out, err)
	}
	f.SetLogs("c1", "hello\nworld\n")
	if out, err := f.Logs(ctx, "c1", 20); err != nil || out != "hello\nworld\n" {
		t.Fatalf("Logs = %q, %v", out, err)
	}
	if err := f.PullImage(ctx, "docker.io/honeygain/honeygain:1.0"); err != nil {
		t.Fatal(err)
	}
	want := []string{"EnsureContainer c1", "Logs c1 20", "Logs c1 20", "PullImage docker.io/honeygain/honeygain:1.0"}
	if got := f.Calls(); !slices.Equal(got, want) {
		t.Fatalf("Calls = %q, want %q", got, want)
	}
}
