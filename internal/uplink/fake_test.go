package uplink

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFakeRunner_RespondFailAndLog(t *testing.T) {
	var logged []string
	f := NewFakeRunner(func(s string) { logged = append(logged, s) })
	f.Respond("ip -j", "generic")
	f.Respond("ip -j -4 addr", "addrs")
	boom := errors.New("boom")
	f.Fail("nft", boom)

	ctx := context.Background()
	if out, err := f.Run(ctx, "", "ip", "-j", "-4", "addr", "show"); err != nil || out != "addrs" {
		t.Fatalf("longest prefix: got %q, %v", out, err)
	}
	if out, err := f.Run(ctx, "", "ip", "-j", "link"); err != nil || out != "generic" {
		t.Fatalf("shorter prefix: got %q, %v", out, err)
	}
	if _, err := f.Run(ctx, "table ip x\n", "nft", "-f", "-"); !errors.Is(err, boom) {
		t.Fatalf("Fail: got %v", err)
	}
	if out, err := f.Run(ctx, "", "true"); err != nil || out != "" {
		t.Fatalf("unmatched: got %q, %v", out, err)
	}
	want := []string{"ip -j -4 addr show", "ip -j link", "nft -f -", "true"}
	if len(logged) != len(want) {
		t.Fatalf("log = %q, want %q", logged, want)
	}
	for i := range want {
		if logged[i] != want[i] {
			t.Fatalf("log[%d] = %q, want %q", i, logged[i], want[i])
		}
	}
	calls := f.Calls()
	if calls[2].Stdin != "table ip x\n" {
		t.Fatalf("stdin not recorded: %+v", calls[2])
	}
}

func TestFakeRunner_StreamLinesUntilCtxEnds(t *testing.T) {
	f := NewFakeRunner(nil)
	f.RespondLines("ip monitor", "a", "b")
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := f.Stream(ctx, "ip", "monitor", "link")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"a", "b"} {
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timeout")
		}
	}
	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("unexpected extra line")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream not closed after cancel")
	}

	f.Fail("ip monitor", errors.New("no ip"))
	if _, err := f.Stream(context.Background(), "ip", "monitor"); err == nil {
		t.Fatal("Stream should fail")
	}
}
