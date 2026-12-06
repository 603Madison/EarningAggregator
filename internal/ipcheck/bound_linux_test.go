package ipcheck

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"testing"
)

func TestBoundRefusesUnusableInterfaceNamesBeforeAnyRequest(t *testing.T) {
	srv, hits := echo(t, http.StatusOK, "203.0.113.24")
	c := NewBound(func() string { return srv.URL })
	for name, iface := range map[string]string{
		"empty":        "",
		"16 bytes":     strings.Repeat("a", 16),
		"long":         strings.Repeat("a", 200),
		"embedded NUL": "eth\x001",
	} {
		t.Run(name, func(t *testing.T) {
			res, err := c.Check(context.Background(), iface)
			if err == nil {
				t.Fatalf("Check(%q) succeeded", iface)
			}
			if errors.Is(err, ErrBadResponse) || errors.Is(err, ErrUnsupported) {
				t.Errorf("err = %v, want a plain interface-name error", err)
			}
			if res != (Result{}) {
				t.Errorf("Result = %+v on error, want the zero value", res)
			}
		})
	}
	if hits.Load() != 0 {
		t.Errorf("echo was requested %d times for refused names, want 0", hits.Load())
	}
}

func TestValidateIfaceAcceptsTheKernelMaximum(t *testing.T) {
	if err := validateIface(strings.Repeat("a", 15)); err != nil {
		t.Errorf("15-byte name refused: %v", err)
	}
	if err := validateIface("eth1"); err != nil {
		t.Errorf("eth1 refused: %v", err)
	}
	if err := validateIface(strings.Repeat("a", 16)); err == nil {
		t.Error("16-byte name accepted, the kernel limit is 15")
	}
}

func TestBoundClientIgnoresEnvironmentProxyAndKeepAlives(t *testing.T) {
	tr, ok := newBoundClient("eth1").Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport is %T, want *http.Transport", newBoundClient("eth1").Transport)
	}
	if tr.Proxy != nil {
		t.Error("Proxy is set: an environment proxy would defeat the interface binding")
	}
	if !tr.DisableKeepAlives {
		t.Error("keep-alives are on: a reused connection would stay on the previous binding")
	}
}

// requireLoopbackBinding skips the test unless this process may set
// SO_BINDTODEVICE on a socket for lo. That needs root (CAP_NET_RAW on older
// kernels).
func requireLoopbackBinding(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("SO_BINDTODEVICE needs root; run as root to exercise the bound dialer")
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Skipf("cannot open a socket here: %v", err)
	}
	defer syscall.Close(fd)
	if err := syscall.SetsockoptString(fd, syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, "lo"); err != nil {
		t.Skipf("SO_BINDTODEVICE on lo is not permitted here: %v", err)
	}
}

// This runs only as root with a loopback device. It proves the dialer applies
// the option and reports a failure; it does not prove routing over a real
// uplink, which only the Pi can.
func TestBoundCheckThroughLoopback(t *testing.T) {
	requireLoopbackBinding(t)
	srv, hits := echo(t, http.StatusOK, "203.0.113.24\n")
	c := NewBound(func() string { return srv.URL })

	res, err := c.Check(context.Background(), "lo")
	if err != nil {
		t.Fatalf("Check via lo: %v", err)
	}
	if want := netip.MustParseAddr("203.0.113.24"); res.IP != want {
		t.Errorf("IP = %v, want %v", res.IP, want)
	}
	if hits.Load() != 1 {
		t.Fatalf("requests = %d, want 1", hits.Load())
	}

	res, err = c.Check(context.Background(), "nope0")
	if err == nil {
		t.Fatalf("Check via a nonexistent interface succeeded, IP %v", res.IP)
	}
	if !errors.Is(err, syscall.ENODEV) {
		t.Errorf("err = %v, want it to wrap ENODEV", err)
	}
	if res != (Result{}) {
		t.Errorf("Result = %+v on error, want the zero value", res)
	}
	if hits.Load() != 1 {
		t.Errorf("requests = %d after the failed bind, want still 1", hits.Load())
	}
}
