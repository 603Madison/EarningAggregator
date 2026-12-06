package uplink

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestApply_RunsForwardingThenPlanInOrderWithStdin(t *testing.T) {
	p := mustPlan(t, threeLinks())
	f := NewFakeRunner(nil)
	if err := Apply(context.Background(), f, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	calls := f.Calls()
	cmds := p.Commands()
	if len(calls) != len(cmds)+1 {
		t.Fatalf("got %d calls, want %d", len(calls), len(cmds)+1)
	}
	if calls[0].Line != "sysctl -w net.ipv4.ip_forward=1" {
		t.Fatalf("first call = %q", calls[0].Line)
	}
	for i, c := range cmds {
		got := calls[i+1]
		if got.Line != strings.Join(c.Args, " ") {
			t.Fatalf("call %d = %q, want %q", i+1, got.Line, strings.Join(c.Args, " "))
		}
		if got.Stdin != c.Stdin {
			t.Fatalf("call %d stdin = %q, want %q", i+1, got.Stdin, c.Stdin)
		}
	}
	if calls[1].Line != "nft -f -" || calls[1].Stdin != p.NFT || p.NFT == "" {
		t.Fatalf("nft ruleset not fed: %+v", calls[1])
	}
	if calls[2].Line != "ip -force -batch -" || !strings.Contains(calls[2].Stdin, "-4 route flush table 101\n") {
		t.Fatalf("flush batch not fed: %+v", calls[2])
	}
}

func TestApply_BestEffortFailureIgnored(t *testing.T) {
	p := mustPlan(t, threeLinks())
	f := NewFakeRunner(nil)
	f.Fail("ip -force -batch", errors.New("RTNETLINK answers: No such file or directory"))
	if err := Apply(context.Background(), f, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got, want := len(f.Calls()), len(p.Commands())+1; got != want {
		t.Fatalf("got %d calls, want %d", got, want)
	}
}

func TestApply_StopsAtFirstFailureAndNamesCommand(t *testing.T) {
	p := mustPlan(t, threeLinks())
	f := NewFakeRunner(nil)
	boom := errors.New("RTNETLINK answers: File exists")
	failing := "ip -4 route add default via 192.168.30.1 dev eth0.30 metric 10 table 102"
	f.Fail(failing, boom)
	err := Apply(context.Background(), f, p)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), failing) || !errors.Is(err, boom) {
		t.Fatalf("error %q does not name %q or wrap cause", err, failing)
	}
	calls := f.Calls()
	if calls[len(calls)-1].Line != failing {
		t.Fatalf("last call = %q, want %q", calls[len(calls)-1].Line, failing)
	}
	for _, c := range calls {
		if c.Line == "ip -4 rule add priority 10002 from 10.89.2.0/24 lookup 102" {
			t.Fatal("ran a command after the failure")
		}
	}
}

func TestApply_NFTFailureTouchesNothingElse(t *testing.T) {
	p := mustPlan(t, threeLinks())
	f := NewFakeRunner(nil)
	f.Fail("nft", errors.New("syntax error"))
	err := Apply(context.Background(), f, p)
	if err == nil || !strings.Contains(err.Error(), "nft -f -") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "masquerade") {
		t.Fatalf("error leaks stdin: %v", err)
	}
	if n := len(f.Calls()); n != 2 {
		t.Fatalf("got %d calls, want sysctl and nft only", n)
	}
}

func TestApply_ForwardingFailureStops(t *testing.T) {
	p := mustPlan(t, []Conn{{Slot: 1, Iface: "eth0", LinkUp: true, Gateway: netip.MustParseAddr("192.168.0.1")}})
	f := NewFakeRunner(nil)
	f.Fail("sysctl", errors.New("permission denied"))
	err := Apply(context.Background(), f, p)
	if err == nil || !strings.Contains(err.Error(), "net.ipv4.ip_forward") {
		t.Fatalf("err = %v", err)
	}
	if n := len(f.Calls()); n != 1 {
		t.Fatalf("got %d calls, want 1", n)
	}
}
