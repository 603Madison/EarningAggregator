package uplink

import (
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"ip":                    "ip",
		"-4":                    "-4",
		"10.89.3.0/24":          "10.89.3.0/24",
		"net.ipv4.ip_forward=1": "net.ipv4.ip_forward=1",
		"":                      "''",
		"a b":                   "'a b'",
		"it's":                  `'it'\''s'`,
		"$(reboot)":             "'$(reboot)'",
		"x;y":                   "'x;y'",
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestScript_Shape(t *testing.T) {
	p := mustPlan(t, []Conn{{Slot: 3, Iface: "wlan0", LinkUp: true, Gateway: netip.MustParseAddr("192.168.1.1")}})
	s := Script(p)
	lines := strings.Split(s, "\n")
	if lines[0] != "set -e" {
		t.Fatalf("first line = %q", lines[0])
	}
	for _, want := range []string{
		"sysctl -w net.ipv4.ip_forward=1",
		"nft -f - <<'EOF'",
		"ip -force -batch - <<'EOF' || true",
		"ip -4 route add blackhole default metric 4096 table 103",
		"ip -4 route add default via 192.168.1.1 dev wlan0 metric 10 table 103",
		"ip -4 rule add priority 10003 from 10.89.3.0/24 lookup 103",
	} {
		if !containsLine(lines, want) {
			t.Errorf("missing line %q in:\n%s", want, s)
		}
	}
	if !strings.Contains(s, p.NFT) {
		t.Error("nft ruleset not embedded verbatim")
	}
	bashCheck(t, s)
}

func TestScript_DelimiterAvoidsContent(t *testing.T) {
	s := Script(Plan{NFT: "EOF\nEOF_1\nflush ruleset\n"})
	if !strings.Contains(s, "nft -f - <<'EOF_2'\nEOF\nEOF_1\nflush ruleset\nEOF_2\n") {
		t.Fatalf("bad heredoc:\n%s", s)
	}
	bashCheck(t, s)
}

func containsLine(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

// bashCheck runs bash -n (syntax only, nothing executes) when bash exists.
func bashCheck(t *testing.T, script string) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Log("bash not available; skipping syntax check")
		return
	}
	path := filepath.Join(t.TempDir(), "plan.sh")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bash, "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v\n%s\n--- script ---\n%s", err, out, script)
	}
}
