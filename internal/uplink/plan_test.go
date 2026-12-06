package uplink

import (
	"flag"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata golden files")

// render prints commands one per line, with any Stdin as a quoted heredoc.
func render(cmds []Cmd) string {
	var b strings.Builder
	for _, c := range cmds {
		if c.BestEffort {
			b.WriteString("# best effort\n")
		}
		b.WriteString(strings.Join(c.Args, " "))
		if c.Stdin != "" {
			b.WriteString(" <<'EOF'\n")
			b.WriteString(c.Stdin)
			if !strings.HasSuffix(c.Stdin, "\n") {
				b.WriteString("\n")
			}
			b.WriteString("EOF")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func mustPlan(t *testing.T, conns []Conn) Plan {
	t.Helper()
	p, err := BuildPlan(conns)
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	return p
}

func threeLinks() []Conn {
	return []Conn{
		{Slot: 1, Iface: "eth0.20", LinkUp: true, Gateway: netip.MustParseAddr("192.168.20.1")},
		{Slot: 2, Iface: "eth0.30", LinkUp: true, Gateway: netip.MustParseAddr("192.168.30.1")},
		{Slot: 3, Iface: "wlan0", LinkUp: true, Gateway: netip.MustParseAddr("192.168.1.1")},
	}
}

func TestPlan_Golden_ThreeLinks(t *testing.T) {
	p := mustPlan(t, threeLinks())
	got := render(p.Commands()[2:])
	path := filepath.Join("testdata", "three_links.golden")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if got != string(want) {
		t.Errorf("Commands()[2:] mismatch\n--- got\n%s\n--- want\n%s", got, want)
	}
}

func TestPlan_Helpers(t *testing.T) {
	if got := Subnet(7); got != netip.MustParsePrefix("10.89.7.0/24") {
		t.Errorf("Subnet(7) = %v", got)
	}
	if got := TableID(7); got != 107 {
		t.Errorf("TableID(7) = %d", got)
	}
}

func TestPlan_FlushBatch(t *testing.T) {
	for _, conns := range [][]Conn{nil, threeLinks()} {
		c := mustPlan(t, conns).Commands()[1]
		if !c.BestEffort {
			t.Error("flush command must be BestEffort")
		}
		if !reflect.DeepEqual(c.Args, []string{"ip", "-force", "-batch", "-"}) {
			t.Errorf("flush Args = %q", c.Args)
		}
		lines := strings.Split(strings.TrimSuffix(c.Stdin, "\n"), "\n")
		if len(lines) != 500 {
			t.Fatalf("flush has %d lines, want 500", len(lines))
		}
		want := map[string]bool{}
		for s := 1; s <= 250; s++ {
			want[fmt.Sprintf("-4 rule del priority %d", 10000+s)] = true
			want[fmt.Sprintf("-4 route flush table %d", 100+s)] = true
		}
		for _, l := range lines {
			if !want[l] {
				t.Errorf("unexpected or repeated flush line %q", l)
			}
			delete(want, l)
		}
		if len(want) != 0 {
			t.Errorf("missing %d flush lines", len(want))
		}
		lastDel, firstFlush := -1, len(lines)
		for i, l := range lines {
			if strings.HasPrefix(l, "-4 rule del ") {
				lastDel = i
			} else if strings.HasPrefix(l, "-4 route flush ") && i < firstFlush {
				firstFlush = i
			}
		}
		if lastDel > firstFlush {
			t.Errorf("rule del line %d comes after route flush line %d", lastDel, firstFlush)
		}
	}
}

func TestPlan_LinkDown_KeepsRuleAndBlackholeOnly(t *testing.T) {
	gw := netip.MustParseAddr("192.168.20.1")
	cases := []Conn{
		{Slot: 4, Iface: "eth0.20", LinkUp: false, Gateway: gw}, // down, gateway known
		{Slot: 4, Iface: "eth0.20", LinkUp: true},               // up, gateway unknown
		{Slot: 4, Iface: "eth0.20", LinkUp: false},              // down, unknown
	}
	for _, c := range cases {
		p := mustPlan(t, []Conn{c})
		wantRules := []Rule{{Priority: 10004, From: netip.MustParsePrefix("10.89.4.0/24"), Table: 104}}
		wantRoutes := []Route{{Table: 104, Blackhole: true, Metric: 4096}}
		if !reflect.DeepEqual(p.Rules, wantRules) {
			t.Errorf("%+v: Rules = %+v", c, p.Rules)
		}
		if !reflect.DeepEqual(p.Routes, wantRoutes) {
			t.Errorf("%+v: Routes = %+v", c, p.Routes)
		}
		got := render(p.Commands()[2:4])
		want := "ip -4 route add blackhole default metric 4096 table 104\n" +
			"ip -4 rule add priority 10004 from 10.89.4.0/24 lookup 104\n"
		if got != want {
			t.Errorf("%+v: commands\n%s\nwant\n%s", c, got, want)
		}
		cmds := p.Commands()
		if len(cmds) != 4 {
			t.Errorf("%+v: %d commands, want 4 (nft, flush, blackhole, rule)", c, len(cmds))
		}
		for _, cmd := range cmds {
			if strings.Contains(strings.Join(cmd.Args, " "), " via ") {
				t.Errorf("%+v: down/unknown link got a via route: %q", c, cmd.Args)
			}
		}
		// The nft barrier still holds for a down link.
		if nft := cmds[0].Stdin; !strings.Contains(nft, `ip saddr 10.89.4.0/24 oifname != "eth0.20" drop`) {
			t.Errorf("%+v: nft lacks forward drop:\n%s", c, nft)
		}
	}
}

func TestPlan_GatewayChange_NewRoute(t *testing.T) {
	a := threeLinks()
	b := threeLinks()
	b[1].Gateway = netip.MustParseAddr("192.168.30.254")
	ca := mustPlan(t, a).Commands()
	cb := mustPlan(t, b).Commands()
	if len(ca) != len(cb) {
		t.Fatalf("command count changed: %d vs %d", len(ca), len(cb))
	}
	diffs := 0
	for i := range ca {
		if reflect.DeepEqual(ca[i], cb[i]) {
			continue
		}
		diffs++
		want := []string{"ip", "-4", "route", "add", "default", "via", "192.168.30.1", "dev", "eth0.30", "metric", "10", "table", "102"}
		if !reflect.DeepEqual(ca[i].Args, want) {
			t.Errorf("unexpected changed command %q", ca[i].Args)
			continue
		}
		want[6] = "192.168.30.254"
		if !reflect.DeepEqual(cb[i].Args, want) {
			t.Errorf("new route = %q, want %q", cb[i].Args, want)
		}
	}
	if diffs != 1 {
		t.Errorf("%d commands changed, want exactly 1", diffs)
	}
}

func TestPlan_NoConns_NoPerConnectionCommands(t *testing.T) {
	p := mustPlan(t, nil)
	if len(p.Rules) != 0 || len(p.Routes) != 0 {
		t.Errorf("Rules=%v Routes=%v, want none", p.Rules, p.Routes)
	}
	cmds := p.Commands()
	if len(cmds) != 2 {
		t.Fatalf("got %d commands, want 2 (nft reset, ip flush):\n%s", len(cmds), render(cmds))
	}
	if !reflect.DeepEqual(cmds[0].Args, []string{"nft", "-f", "-"}) {
		t.Errorf("first command = %q", cmds[0].Args)
	}
	if !reflect.DeepEqual(cmds[1].Args, []string{"ip", "-force", "-batch", "-"}) || !cmds[1].BestEffort {
		t.Errorf("second command = %+v, want best-effort flush batch", cmds[1].Args)
	}
	want := "table ip earnings\ndelete table ip earnings\n"
	if cmds[0].Stdin != want || p.NFT != want {
		t.Errorf("nft = %q, want %q", cmds[1].Stdin, want)
	}
}

func TestPlan_InvalidIface_Error(t *testing.T) {
	bad := []string{"eth0; drop", "", strings.Repeat("e", 16), `a"b`, "-x", ".", "..", "eth0\n", "eth 0", "eth0}"}
	for _, iface := range bad {
		if _, err := BuildPlan([]Conn{{Slot: 1, Iface: iface, LinkUp: true}}); err == nil {
			t.Errorf("iface %q: want error", iface)
		}
	}
	for _, iface := range []string{"eth0", "_x", "br-lan", strings.Repeat("e", 15), "eth0.20"} {
		if _, err := BuildPlan([]Conn{{Slot: 1, Iface: iface}}); err != nil {
			t.Errorf("iface %q: %v", iface, err)
		}
	}
}

func TestPlan_InvalidSlotOrDuplicate_Error(t *testing.T) {
	cases := map[string][]Conn{
		"slot 0":         {{Slot: 0, Iface: "eth0"}},
		"slot 251":       {{Slot: 251, Iface: "eth0"}},
		"negative slot":  {{Slot: -1, Iface: "eth0"}},
		"duplicate slot": {{Slot: 1, Iface: "eth0"}, {Slot: 1, Iface: "eth1"}},
		"duplicate if":   {{Slot: 1, Iface: "eth0"}, {Slot: 2, Iface: "eth0"}},
	}
	for name, conns := range cases {
		if _, err := BuildPlan(conns); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	for _, s := range []int{1, 250} {
		if _, err := BuildPlan([]Conn{{Slot: s, Iface: "eth0"}}); err != nil {
			t.Errorf("slot %d: %v", s, err)
		}
	}
}

func TestPlan_Deterministic(t *testing.T) {
	a := threeLinks()
	b := []Conn{a[2], a[0], a[1]}
	pa, pb := mustPlan(t, a), mustPlan(t, b)
	if !reflect.DeepEqual(pa, pb) {
		t.Errorf("plan depends on input order:\n%+v\n%+v", pa, pb)
	}
	if !reflect.DeepEqual(pa.Commands(), pb.Commands()) {
		t.Error("commands depend on input order")
	}
	if !reflect.DeepEqual(pa.Commands(), pa.Commands()) {
		t.Error("Commands not stable across calls")
	}
}

func TestPlan_NFTFirst(t *testing.T) {
	for _, conns := range [][]Conn{nil, threeLinks()} {
		p := mustPlan(t, conns)
		c := p.Commands()[0]
		if !reflect.DeepEqual(c.Args, []string{"nft", "-f", "-"}) {
			t.Errorf("Commands()[0].Args = %q, want nft -f -", c.Args)
		}
		if c.Stdin != p.NFT {
			t.Errorf("Commands()[0].Stdin != Plan.NFT")
		}
		if c.BestEffort {
			t.Error("nft must not be BestEffort")
		}
	}
}

func TestPlan_NonIPv4Gateway_TreatedAsUnknown(t *testing.T) {
	conns := []Conn{
		{Slot: 1, Iface: "eth0", LinkUp: true, Gateway: netip.MustParseAddr("fe80::1")},
		{Slot: 2, Iface: "eth1", LinkUp: true, Gateway: netip.MustParseAddr("192.168.2.1")},
		{Slot: 3, Iface: "eth2", LinkUp: true, Gateway: netip.MustParseAddr("::ffff:192.168.3.1")},
	}
	p := mustPlan(t, conns)
	if len(p.Rules) != 3 {
		t.Errorf("Rules = %+v, want 3", p.Rules)
	}
	wantRoutes := []Route{
		{Table: 101, Blackhole: true, Metric: 4096},
		{Table: 102, Blackhole: true, Metric: 4096},
		{Table: 102, Dev: "eth1", Via: netip.MustParseAddr("192.168.2.1"), Metric: 10},
		{Table: 103, Blackhole: true, Metric: 4096},
		{Table: 103, Dev: "eth2", Via: netip.MustParseAddr("192.168.3.1"), Metric: 10},
	}
	if !reflect.DeepEqual(p.Routes, wantRoutes) {
		t.Errorf("Routes =\n%+v\nwant\n%+v", p.Routes, wantRoutes)
	}
	out := render(p.Commands())
	if !strings.Contains(out, "ip -4 route add default via 192.168.3.1 dev eth2 metric 10 table 103\n") {
		t.Errorf("mapped gateway not rendered as plain IPv4:\n%s", out)
	}
	if strings.Contains(out, "fe80") || strings.Contains(out, "::ffff") {
		t.Errorf("IPv6 text reached commands:\n%s", out)
	}
}
