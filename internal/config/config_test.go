package config

import "testing"

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoad_Defaults(t *testing.T) {
	got, err := Load(nil, envFrom(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		Listen:       ":8080",
		DataDir:      "/data",
		EngineSocket: "/run/podman/podman.sock",
		DryRun:       false,
	}
	if got != want {
		t.Errorf("Load defaults = %+v, want %+v", got, want)
	}
}

func TestLoad_EnvOverridesDefault(t *testing.T) {
	env := envFrom(map[string]string{
		"EARNINGS_LISTEN":        "127.0.0.1:9000",
		"EARNINGS_DATA":          "/srv/earnings",
		"EARNINGS_ENGINE_SOCKET": "/var/run/docker.sock",
	})
	got, err := Load(nil, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		Listen:       "127.0.0.1:9000",
		DataDir:      "/srv/earnings",
		EngineSocket: "/var/run/docker.sock",
		DryRun:       false,
	}
	if got != want {
		t.Errorf("Load with env = %+v, want %+v", got, want)
	}
}

func TestLoad_FlagOverridesEnv(t *testing.T) {
	env := envFrom(map[string]string{
		"EARNINGS_LISTEN":        "127.0.0.1:9000",
		"EARNINGS_DATA":          "/srv/earnings",
		"EARNINGS_ENGINE_SOCKET": "/var/run/docker.sock",
	})
	args := []string{
		"--listen", "0.0.0.0:7000",
		"--data", "/tmp/earnings",
		"--engine-socket", "/run/user/1000/podman/podman.sock",
		"--dry-run",
	}
	got, err := Load(args, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		Listen:       "0.0.0.0:7000",
		DataDir:      "/tmp/earnings",
		EngineSocket: "/run/user/1000/podman/podman.sock",
		DryRun:       true,
	}
	if got != want {
		t.Errorf("Load with flags = %+v, want %+v", got, want)
	}
}
