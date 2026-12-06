// Package uplink turns the wanted connections into the exact ip and nft
// commands that make each container subnet leave only through its own uplink.
//
// Everything here is pure: no I/O, no clock, no randomness. The same input
// always gives the same Plan and the same Commands.
package uplink

import (
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	// MinSlot and MaxSlot bound a connection's slot; the slot picks its
	// subnet (10.89.<slot>.0/24), table (100+slot) and rule priority (10000+slot).
	MinSlot = 1
	MaxSlot = 250

	// BlackholeMetric is the metric of the blackhole default every table
	// carries, so a subnet never falls through to the main table.
	BlackholeMetric = 4096
	// GatewayMetric is the metric of the real default route, present only
	// while the link is up and its gateway is known.
	GatewayMetric = 10

	nftTable = "earnings"
)

// ifaceRE is the only interface-name shape allowed into ip or nft text.
var ifaceRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,14}$`)

// Conn is one connection as seen right now. A zero Gateway means unknown.
type Conn struct {
	Slot    int
	Iface   string
	LinkUp  bool
	Gateway netip.Addr
}

// Rule is a policy routing rule: traffic from From looks up Table.
type Rule struct {
	Priority int
	From     netip.Prefix
	Table    int
}

// Route is a default route in a per-connection table: either a blackhole or
// a real route via Via on Dev.
type Route struct {
	Table     int
	Dev       string
	Via       netip.Addr
	Blackhole bool
	Metric    int
}

// Plan is the full wanted routing and firewall state owned by this app.
type Plan struct {
	Rules  []Rule
	Routes []Route
	NFT    string
}

// Cmd is one command to run: Args[0] is the program. BestEffort commands
// may fail without failing the apply.
type Cmd struct {
	Args       []string
	Stdin      string
	BestEffort bool
}

// Subnet is the container subnet of a slot: 10.89.<slot>.0/24.
func Subnet(slot int) netip.Prefix {
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 89, byte(slot), 0}), 24)
}

// TableID is the routing table of a slot: 100+slot.
func TableID(slot int) int { return 100 + slot }

// rulePriority is the policy rule priority of a slot: 10000+slot.
func rulePriority(slot int) int { return 10000 + slot }

// BuildPlan validates conns and returns the plan. Input order does not matter.
func BuildPlan(conns []Conn) (Plan, error) {
	sorted := make([]Conn, len(conns))
	copy(sorted, conns)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Slot < sorted[j].Slot })

	slots := map[int]bool{}
	ifaces := map[string]bool{}
	for _, c := range sorted {
		if c.Slot < MinSlot || c.Slot > MaxSlot {
			return Plan{}, fmt.Errorf("uplink: slot %d outside %d..%d", c.Slot, MinSlot, MaxSlot)
		}
		if !ifaceRE.MatchString(c.Iface) {
			return Plan{}, fmt.Errorf("uplink: slot %d: invalid interface name %q", c.Slot, c.Iface)
		}
		if slots[c.Slot] {
			return Plan{}, fmt.Errorf("uplink: duplicate slot %d", c.Slot)
		}
		if ifaces[c.Iface] {
			return Plan{}, fmt.Errorf("uplink: duplicate interface %q", c.Iface)
		}
		slots[c.Slot] = true
		ifaces[c.Iface] = true
	}

	var p Plan
	for _, c := range sorted {
		t := TableID(c.Slot)
		p.Rules = append(p.Rules, Rule{Priority: rulePriority(c.Slot), From: Subnet(c.Slot), Table: t})
		p.Routes = append(p.Routes, Route{Table: t, Blackhole: true, Metric: BlackholeMetric})
		// An IPv4-mapped gateway counts as IPv4; any other non-IPv4 gateway
		// is treated as unknown, leaving only the blackhole.
		if gw := c.Gateway.Unmap(); c.LinkUp && gw.Is4() {
			p.Routes = append(p.Routes, Route{Table: t, Dev: c.Iface, Via: gw, Metric: GatewayMetric})
		}
	}
	p.NFT = buildNFT(sorted)
	return p, nil
}

// buildNFT renders the nft script. The leading "table" then "delete table"
// make the whole file one atomic replace that works whether or not the table
// exists yet. Interface names are validated and quoted.
func buildNFT(conns []Conn) string {
	var b strings.Builder
	fmt.Fprintf(&b, "table ip %s\n", nftTable)
	fmt.Fprintf(&b, "delete table ip %s\n", nftTable)
	if len(conns) == 0 {
		return b.String()
	}
	fmt.Fprintf(&b, "table ip %s {\n", nftTable)
	b.WriteString("\tchain postrouting {\n")
	b.WriteString("\t\ttype nat hook postrouting priority 100; policy accept;\n")
	for _, c := range conns {
		fmt.Fprintf(&b, "\t\tip saddr %s oifname %q masquerade\n", Subnet(c.Slot), c.Iface)
	}
	b.WriteString("\t}\n")
	b.WriteString("\tchain forward {\n")
	b.WriteString("\t\ttype filter hook forward priority -10; policy accept;\n")
	for _, c := range conns {
		fmt.Fprintf(&b, "\t\tip saddr %s oifname != %q drop\n", Subnet(c.Slot), c.Iface)
	}
	b.WriteString("\t}\n")
	b.WriteString("}\n")
	return b.String()
}

// Commands returns the commands that bring the system to exactly this plan:
//
//  1. nft -f - with Plan.NFT, replacing the earnings table atomically. It
//     goes first because its forward drop depends only on oifname, so every
//     subnet is already fenced to its own interface during the flush below,
//     even on first apply or after an interface change;
//  2. a best-effort ip batch that deletes every rule and flushes every table
//     this app could own (slots 1..250), clearing stale state;
//  3. per table, sorted by slot: the blackhole default, the real default if
//     any, and only then the rule that sends the subnet to the table, so a
//     rule never points at a table without its blackhole.
func (p Plan) Commands() []Cmd {
	var flush strings.Builder
	for s := MinSlot; s <= MaxSlot; s++ {
		fmt.Fprintf(&flush, "-4 rule del priority %d\n", rulePriority(s))
	}
	for s := MinSlot; s <= MaxSlot; s++ {
		fmt.Fprintf(&flush, "-4 route flush table %d\n", TableID(s))
	}
	cmds := []Cmd{
		{Args: []string{"nft", "-f", "-"}, Stdin: p.NFT},
		{Args: []string{"ip", "-force", "-batch", "-"}, Stdin: flush.String(), BestEffort: true},
	}

	for _, r := range p.Rules {
		for _, rt := range p.Routes {
			if rt.Table != r.Table {
				continue
			}
			tbl := strconv.Itoa(rt.Table)
			metric := strconv.Itoa(rt.Metric)
			if rt.Blackhole {
				cmds = append(cmds, Cmd{Args: []string{"ip", "-4", "route", "add", "blackhole", "default", "metric", metric, "table", tbl}})
			} else {
				cmds = append(cmds, Cmd{Args: []string{"ip", "-4", "route", "add", "default", "via", rt.Via.String(), "dev", rt.Dev, "metric", metric, "table", tbl}})
			}
		}
		cmds = append(cmds, Cmd{Args: []string{"ip", "-4", "rule", "add", "priority", strconv.Itoa(r.Priority), "from", r.From.String(), "lookup", strconv.Itoa(r.Table)}})
	}
	return cmds
}
