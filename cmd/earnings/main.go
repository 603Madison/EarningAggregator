// Command earnings is the Earnings Aggregator service.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"

	"github.com/603madison/earningaggregator/internal/config"
	"github.com/603madison/earningaggregator/internal/uplink"
)

func main() {
	// Subcommands go first: config.Load ignores positional arguments.
	if len(os.Args) > 1 && os.Args[1] == "plan" {
		os.Exit(runPlan(os.Args[2:], os.Stdout, os.Stderr))
	}
	cfg, err := config.Load(os.Args[1:], os.Getenv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "earnings:", err)
		os.Exit(2)
	}
	// Real wiring (store, engine, reconciler, HTTP server) arrives in a later task.
	fmt.Printf("%+v\n", cfg)
}

// runPlan implements "earnings plan --slot N --iface X [--gateway G]": it
// prints the routing plan for one connection as a shell script and touches
// nothing. It returns the exit code.
func runPlan(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("earnings plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	slot := fs.Int("slot", 0, fmt.Sprintf("connection slot, %d..%d (required)", uplink.MinSlot, uplink.MaxSlot))
	iface := fs.String("iface", "", "uplink interface name (required)")
	gateway := fs.String("gateway", "", "IPv4 gateway; omit if unknown (only the blackhole route is planned)")
	fail := func(msg string) int {
		fmt.Fprintln(stderr, "earnings plan:", msg)
		return 2
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return fail(err.Error())
	}
	if fs.NArg() > 0 {
		return fail(fmt.Sprintf("unexpected argument %q", fs.Arg(0)))
	}
	if *slot == 0 {
		return fail("--slot is required")
	}
	if *iface == "" {
		return fail("--iface is required")
	}
	conn := uplink.Conn{Slot: *slot, Iface: *iface, LinkUp: true}
	if *gateway != "" {
		gw, err := netip.ParseAddr(*gateway)
		if err != nil || !gw.Unmap().Is4() {
			return fail(fmt.Sprintf("--gateway %q is not an IPv4 address", *gateway))
		}
		conn.Gateway = gw
	}
	p, err := uplink.BuildPlan([]uplink.Conn{conn})
	if err != nil {
		return fail(err.Error())
	}
	fmt.Fprint(stdout, uplink.Script(p))
	return 0
}
