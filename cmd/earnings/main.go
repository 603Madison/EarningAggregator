// Command earnings is the Earnings Aggregator service.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/603madison/earningaggregator/internal/config"
)

func main() {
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
