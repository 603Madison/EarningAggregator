package uplink

import (
	"context"
	"fmt"
	"strings"
)

// forwardCmd turns on IPv4 forwarding, which every plan needs.
var forwardCmd = Cmd{Args: []string{"sysctl", "-w", "net.ipv4.ip_forward=1"}}

// Apply enables IPv4 forwarding, then runs p.Commands() in order, feeding
// each command its Stdin. A failed BestEffort command is ignored; any other
// failure stops Apply, and the error names the command (never its Stdin).
// p must come from BuildPlan.
func Apply(ctx context.Context, r Runner, p Plan) error {
	if err := run(ctx, r, forwardCmd); err != nil {
		return fmt.Errorf("uplink: enable IPv4 forwarding: %w", err)
	}
	for _, c := range p.Commands() {
		if err := run(ctx, r, c); err != nil && !c.BestEffort {
			return fmt.Errorf("uplink: apply: %w", err)
		}
	}
	return nil
}

func run(ctx context.Context, r Runner, c Cmd) error {
	if _, err := r.Run(ctx, c.Stdin, c.Args[0], c.Args[1:]...); err != nil {
		return fmt.Errorf("%s: %w", strings.Join(c.Args, " "), err)
	}
	return nil
}
