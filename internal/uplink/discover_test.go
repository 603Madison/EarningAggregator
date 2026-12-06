package uplink

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func fixtureRunner(t *testing.T) *FakeRunner {
	f := NewFakeRunner(nil)
	f.Respond("ip -j -d link show", fixture(t, "ip_link.json"))
	f.Respond("ip -j -4 addr show", fixture(t, "ip_addr.json"))
	f.Respond("ip -j -4 route show default", fixture(t, "ip_route.json"))
	return f
}

func wirelessOnly(names ...string) func(string) bool {
	m := map[string]bool{}
	for _, n := range names {
		m["/sys/class/net/"+n+"/wireless"] = true
	}
	return func(p string) bool { return m[p] }
}

func TestDiscover_Fixtures(t *testing.T) {
	got, err := Discover(context.Background(), fixtureRunner(t), wirelessOnly("wlan0"))
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	// lo, podman0, veth*, docker0, br-*, cni* and an invalid name are skipped;
	// eth0.20 has two default routes (lowest metric wins); eth0.30 has none;
	// podman0's default route is ignored with podman0.
	want := []Link{
		{Name: "eth0.20", Up: true, Kind: "vlan", VLANID: 20,
			Addr: netip.MustParseAddr("192.168.20.5"), Gateway: netip.MustParseAddr("192.168.20.1")},
		{Name: "eth0.30", Up: true, Kind: "vlan", VLANID: 30,
			Addr: netip.MustParseAddr("192.168.30.7")},
		{Name: "wlan0", Up: true, Kind: "wifi",
			Addr: netip.MustParseAddr("192.168.1.50"), Gateway: netip.MustParseAddr("192.168.1.1")},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d links %+v, want %+v", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("link %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if got[1].Gateway.IsValid() {
		t.Errorf("eth0.30 has no default route but Gateway = %v", got[1].Gateway)
	}
}

func TestDiscover_EthernetOtherAndDown(t *testing.T) {
	f := NewFakeRunner(nil)
	f.Respond("ip -j -d link show", `[
 {"ifname":"eth0","flags":["BROADCAST","MULTICAST","UP","LOWER_UP"],"operstate":"UP","link_type":"ether"},
 {"ifname":"eth1","flags":["NO-CARRIER","BROADCAST","MULTICAST","UP"],"operstate":"DOWN","link_type":"ether"},
 {"ifname":"usb0","flags":["BROADCAST","MULTICAST"],"operstate":"DOWN","link_type":"none","linkinfo":{"info_kind":"tun"}}
]`)
	f.Respond("ip -j -4 addr show", `[]`)
	f.Respond("ip -j -4 route show default", `[{"dst":"default","gateway":"fe80::1","dev":"eth0"}]`)
	got, err := Discover(context.Background(), f, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	want := []Link{
		{Name: "eth0", Up: true, Kind: "ethernet"},
		{Name: "eth1", Up: false, Kind: "ethernet"},
		{Name: "usb0", Up: false, Kind: "other"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("link %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestDiscover_Errors(t *testing.T) {
	for _, failing := range []string{"ip -j -d link show", "ip -j -4 addr show", "ip -j -4 route show default"} {
		f := fixtureRunner(t)
		f.Fail(failing, errors.New("boom"))
		if _, err := Discover(context.Background(), f, wirelessOnly()); err == nil {
			t.Errorf("%s failing: expected error", failing)
		}
	}
	f := fixtureRunner(t)
	f.Respond("ip -j -d link show", "not json")
	if _, err := Discover(context.Background(), f, wirelessOnly()); err == nil {
		t.Error("bad JSON: expected error")
	}
}
