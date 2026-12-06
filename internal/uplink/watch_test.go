package uplink

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// fastWatch lowers the debounce and restart delay for one test.
func fastWatch(t *testing.T, debounce, restart time.Duration) {
	t.Helper()
	od, or := watchDebounce, watchRestartDelay
	watchDebounce, watchRestartDelay = debounce, restart
	t.Cleanup(func() { watchDebounce, watchRestartDelay = od, or })
}

func waitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("channel not closed after ctx ended")
		}
	}
}

func TestWatch_CollapsesBurstIntoOneKick(t *testing.T) {
	fastWatch(t, 50*time.Millisecond, time.Hour)
	var mu sync.Mutex
	var logged []string
	f := NewFakeRunner(func(s string) { mu.Lock(); logged = append(logged, s); mu.Unlock() })
	lines := make([]string, 10)
	for i := range lines {
		lines[i] = "3: wlan0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 state UP"
	}
	f.RespondLines("ip monitor link address route", lines...)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := Watch(ctx, f)
	if cap(ch) != 1 {
		t.Fatalf("cap = %d, want 1", cap(ch))
	}
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("no kick")
	}
	select {
	case <-ch:
		t.Fatal("second kick for one burst")
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	waitClosed(t, ch)
	mu.Lock()
	defer mu.Unlock()
	if len(logged) != 1 || logged[0] != "ip monitor link address route" {
		t.Fatalf("ran %q", logged)
	}
}

func TestWatch_RestartsAfterFailure(t *testing.T) {
	fastWatch(t, 10*time.Millisecond, 10*time.Millisecond)
	var mu sync.Mutex
	starts := 0
	f := NewFakeRunner(func(s string) {
		if strings.HasPrefix(s, "ip monitor") {
			mu.Lock()
			starts++
			mu.Unlock()
		}
	})
	f.Fail("ip monitor", errors.New("exec: ip: not found"))
	ctx, cancel := context.WithCancel(context.Background())
	ch := Watch(ctx, f)
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := starts
		mu.Unlock()
		if n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d starts", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	waitClosed(t, ch)
}

func TestWatch_ClosesWhenCtxEnds(t *testing.T) {
	fastWatch(t, 10*time.Millisecond, time.Hour)
	f := NewFakeRunner(nil)
	ctx, cancel := context.WithCancel(context.Background())
	ch := Watch(ctx, f)
	cancel()
	waitClosed(t, ch)
}

// flakyRunner fails Stream the first time, then delegates to a FakeRunner.
type flakyRunner struct {
	*FakeRunner
	mu    sync.Mutex
	calls int
}

func (r *flakyRunner) Stream(ctx context.Context, name string, args ...string) (<-chan string, error) {
	r.mu.Lock()
	r.calls++
	n := r.calls
	r.mu.Unlock()
	if n == 1 {
		return nil, errors.New("exec: ip: not found")
	}
	return r.FakeRunner.Stream(ctx, name, args...)
}

func TestWatch_KicksAfterRestart(t *testing.T) {
	// Changes may have happened while ip monitor was not running, so a
	// successful restart kicks once even with no lines.
	fastWatch(t, 10*time.Millisecond, 10*time.Millisecond)
	r := &flakyRunner{FakeRunner: NewFakeRunner(nil)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := Watch(ctx, r)
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("no kick after restart")
	}
	cancel()
	waitClosed(t, ch)
}
