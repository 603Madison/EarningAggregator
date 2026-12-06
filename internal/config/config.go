// Package config resolves the service's settings from defaults, environment
// variables and command-line flags, in that order of increasing precedence.
package config

import "flag"

// Defaults used when neither an environment variable nor a flag is given.
const (
	DefaultListen       = ":8080"
	DefaultDataDir      = "/data"
	DefaultEngineSocket = "/run/podman/podman.sock"
)

// Config holds the service's startup settings.
type Config struct {
	// Listen is the address the HTTP server binds to.
	Listen string
	// DataDir is the folder holding the database and the sealing key.
	DataDir string
	// EngineSocket is the container engine's Docker-compatible socket.
	EngineSocket string
	// DryRun logs the planned commands and touches neither the host nor the engine.
	DryRun bool
}

// Load builds a Config. A flag beats an environment variable, which beats the
// default. env looks up an environment variable (pass os.Getenv in production);
// args are the command-line arguments without the program name.
func Load(args []string, env func(string) string) (Config, error) {
	cfg := Config{
		Listen:       fromEnv(env, "EARNINGS_LISTEN", DefaultListen),
		DataDir:      fromEnv(env, "EARNINGS_DATA", DefaultDataDir),
		EngineSocket: fromEnv(env, "EARNINGS_ENGINE_SOCKET", DefaultEngineSocket),
	}

	fs := flag.NewFlagSet("earnings", flag.ContinueOnError)
	fs.StringVar(&cfg.Listen, "listen", cfg.Listen, "address to listen on (env EARNINGS_LISTEN)")
	fs.StringVar(&cfg.DataDir, "data", cfg.DataDir, "data folder (env EARNINGS_DATA)")
	fs.StringVar(&cfg.EngineSocket, "engine-socket", cfg.EngineSocket, "container engine socket (env EARNINGS_ENGINE_SOCKET)")
	fs.BoolVar(&cfg.DryRun, "dry-run", cfg.DryRun, "log planned commands without touching the host or the engine")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// fromEnv returns the variable's value, or def when it is unset or empty.
func fromEnv(env func(string) string, key, def string) string {
	if v := env(key); v != "" {
		return v
	}
	return def
}
