package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlan_PrintsRunnableScript(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runPlan([]string{"--slot", "3", "--iface", "wlan0", "--gateway", "192.168.1.1"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	lines := strings.Split(out.String(), "\n")
	for _, want := range []string{
		"set -e",
		"ip -4 rule add priority 10003 from 10.89.3.0/24 lookup 103",
		"ip -4 route add default via 192.168.1.1 dev wlan0 metric 10 table 103",
	} {
		found := false
		for _, l := range lines {
			if l == want {
				found = true
			}
		}
		if !found {
			t.Errorf("missing line %q in:\n%s", want, out.String())
		}
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	path := filepath.Join(t.TempDir(), "plan.sh")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := exec.Command(bash, "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("bash -n rejected output: %v\n%s", err, b)
	}
}

func TestPlan_NoGatewayLeavesOnlyBlackhole(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := runPlan([]string{"--slot", "2", "--iface", "eth0.30"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	s := out.String()
	if !strings.Contains(s, "ip -4 route add blackhole default metric 4096 table 102\n") {
		t.Errorf("no blackhole:\n%s", s)
	}
	if strings.Contains(s, " via ") {
		t.Errorf("unexpected via route:\n%s", s)
	}
}

func TestPlan_InvalidInput(t *testing.T) {
	cases := [][]string{
		{},
		{"--iface", "wlan0"},
		{"--slot", "3"},
		{"--slot", "0", "--iface", "wlan0"},
		{"--slot", "251", "--iface", "wlan0"},
		{"--slot", "x", "--iface", "wlan0"},
		{"--slot", "3", "--iface", "wlan0; reboot"},
		{"--slot", "3", "--iface", "wlan0", "--gateway", "nope"},
		{"--slot", "3", "--iface", "wlan0", "--gateway", "fe80::1"},
		{"--slot", "3", "--iface", "wlan0", "extra"},
		{"--bogus"},
	}
	for _, args := range cases {
		var out, errOut bytes.Buffer
		code := runPlan(args, &out, &errOut)
		if code != 2 {
			t.Errorf("%q: exit %d, want 2", args, code)
		}
		if out.Len() != 0 {
			t.Errorf("%q: printed a script on error:\n%s", args, out.String())
		}
		if !strings.Contains(errOut.String(), "earnings plan:") {
			t.Errorf("%q: unclear error %q", args, errOut.String())
		}
	}
}
