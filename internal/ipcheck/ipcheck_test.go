package ipcheck

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// echo starts a test server that answers every request with the given status
// and body, and counts the requests it receives.
func echo(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// checkerFor builds a Checker that sends its requests to srv with srv's own
// client, ignoring the interface name.
func checkerFor(srv *httptest.Server) Checker {
	return NewWithClient(
		func() string { return srv.URL },
		func(string) *http.Client { return srv.Client() },
	)
}

// lowerTimeout shortens the package timeout for one test.
func lowerTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := Timeout
	Timeout = d
	t.Cleanup(func() { Timeout = old })
}

func TestCheckReturnsThePublicIP(t *testing.T) {
	srv, hits := echo(t, http.StatusOK, "203.0.113.24\n")
	res, err := checkerFor(srv).Check(context.Background(), "eth1")
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if want := netip.MustParseAddr("203.0.113.24"); res.IP != want {
		t.Errorf("IP = %v, want %v", res.IP, want)
	}
	if res.Latency <= 0 {
		t.Errorf("Latency = %v, want a positive duration", res.Latency)
	}
	if hits.Load() != 1 {
		t.Errorf("requests = %d, want 1", hits.Load())
	}
}

func TestCheckAcceptsABodyOfExactly64Bytes(t *testing.T) {
	body := "203.0.113.24" + strings.Repeat(" ", 52)
	if len(body) != 64 {
		t.Fatalf("test body is %d bytes, want 64", len(body))
	}
	srv, _ := echo(t, http.StatusOK, body)
	res, err := checkerFor(srv).Check(context.Background(), "eth1")
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if want := netip.MustParseAddr("203.0.113.24"); res.IP != want {
		t.Errorf("IP = %v, want %v", res.IP, want)
	}
}

func TestCheckAcceptsIPv4MappedAnswer(t *testing.T) {
	srv, _ := echo(t, http.StatusOK, "::ffff:203.0.113.24")
	res, err := checkerFor(srv).Check(context.Background(), "eth1")
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if want := netip.MustParseAddr("203.0.113.24"); res.IP != want || !res.IP.Is4() {
		t.Errorf("IP = %v (Is4 %v), want plain IPv4 %v", res.IP, res.IP.Is4(), want)
	}
}

func TestCheckBadAnswersAreErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"html page", 200, "<!DOCTYPE html><html><body>Sign in to continue</body></html>"},
		{"empty body", 200, ""},
		{"whitespace only", 200, " \n\t"},
		{"body over 64 bytes", 200, strings.Repeat("1", 65)},
		{"valid IP padded to 65 bytes", 200, "203.0.113.24" + strings.Repeat(" ", 53)},
		{"server error", 500, "203.0.113.24"},
		{"not found", 404, "203.0.113.24"},
		{"two addresses", 200, "203.0.113.24 198.51.100.7"},
		{"text", 200, "your address is 203.0.113.24"},
		{"loopback", 200, "127.0.0.1"},
		{"private 10/8", 200, "10.0.0.5"},
		{"private 192.168/16", 200, "192.168.1.20"},
		{"unspecified", 200, "0.0.0.0"},
		{"link-local", 200, "169.254.10.20"},
		{"multicast", 200, "224.0.0.1"},
		{"IPv6 loopback", 200, "::1"},
		{"IPv6 public", 200, "2001:db8::1"},
		{"IPv4-mapped loopback", 200, "::ffff:127.0.0.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := echo(t, tc.status, tc.body)
			res, err := checkerFor(srv).Check(context.Background(), "eth1")
			if !errors.Is(err, ErrBadResponse) {
				t.Fatalf("err = %v, want ErrBadResponse", err)
			}
			if res != (Result{}) {
				t.Errorf("Result = %+v on error, want the zero value", res)
			}
			if got := err.Error(); len(got) > 200 {
				t.Errorf("error text is %d bytes, want a short reason: %q", len(got), got)
			}
		})
	}
}

func TestCheckErrorQuotesAtMost40BytesOfBody(t *testing.T) {
	srv, _ := echo(t, http.StatusOK, "<html>"+strings.Repeat("X", 50))
	_, err := checkerFor(srv).Check(context.Background(), "eth1")
	if !errors.Is(err, ErrBadResponse) {
		t.Fatalf("err = %v, want ErrBadResponse", err)
	}
	if strings.Contains(err.Error(), strings.Repeat("X", 35)) {
		t.Errorf("error quotes more than 40 bytes of the body: %q", err)
	}
}

func TestCheckRedirectIsNotFollowed(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte("203.0.113.24"))
	}))
	t.Cleanup(target.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	res, err := checkerFor(redirector).Check(context.Background(), "eth1")
	if !errors.Is(err, ErrBadResponse) {
		t.Fatalf("err = %v, want ErrBadResponse", err)
	}
	if res != (Result{}) {
		t.Errorf("Result = %+v on error, want the zero value", res)
	}
	if targetHits.Load() != 0 {
		t.Errorf("redirect target was requested %d times, want 0", targetHits.Load())
	}
}

func TestCheckStallTimesOut(t *testing.T) {
	lowerTimeout(t, 150*time.Millisecond)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	start := time.Now()
	res, err := checkerFor(srv).Check(context.Background(), "eth1")
	if err == nil {
		t.Fatal("Check succeeded against a stalled echo")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want a deadline error", err)
	}
	if res != (Result{}) {
		t.Errorf("Result = %+v on error, want the zero value", res)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("Check took %v, want it to give up near the lowered timeout", took)
	}
}

func TestCheckStalledBodyTimesOut(t *testing.T) {
	lowerTimeout(t, 150*time.Millisecond)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("203.0.113."))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	res, err := checkerFor(srv).Check(context.Background(), "eth1")
	if err == nil {
		t.Fatalf("Check succeeded against a half-sent body, IP %v", res.IP)
	}
	if res != (Result{}) {
		t.Errorf("Result = %+v on error, want the zero value", res)
	}
}

func TestCheckCancelledContextMakesNoRequest(t *testing.T) {
	srv, hits := echo(t, http.StatusOK, "203.0.113.24")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := checkerFor(srv).Check(ctx, "eth1")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if res != (Result{}) {
		t.Errorf("Result = %+v on error, want the zero value", res)
	}
	if hits.Load() != 0 {
		t.Errorf("requests = %d, want 0", hits.Load())
	}
}

func TestCheckRefusesUnusableURLs(t *testing.T) {
	var clientCalls atomic.Int32
	client := func(string) *http.Client {
		clientCalls.Add(1)
		return http.DefaultClient
	}
	for _, raw := range []string{
		"",
		"   ",
		"::not a url::",
		"api.ipify.org",
		"ftp://example.com/ip",
		"file:///etc/passwd",
		"http://",
		"https:///path",
	} {
		t.Run(raw, func(t *testing.T) {
			var urlCalls int
			c := NewWithClient(func() string { urlCalls++; return raw }, client)
			res, err := c.Check(context.Background(), "eth1")
			if err == nil {
				t.Fatalf("Check(%q) succeeded", raw)
			}
			if res != (Result{}) {
				t.Errorf("Result = %+v on error, want the zero value", res)
			}
			if urlCalls != 1 {
				t.Errorf("echoURL called %d times, want once", urlCalls)
			}
		})
	}
	if n := clientCalls.Load(); n != 0 {
		t.Errorf("client built %d times for unusable URLs, want 0 (no request)", n)
	}
}

func TestCheckCallsEchoURLOncePerCheck(t *testing.T) {
	srv, _ := echo(t, http.StatusOK, "203.0.113.24")
	var calls int
	c := NewWithClient(
		func() string { calls++; return srv.URL },
		func(string) *http.Client { return srv.Client() },
	)
	for i := 1; i <= 3; i++ {
		if _, err := c.Check(context.Background(), "eth1"); err != nil {
			t.Fatalf("Check %d: %v", i, err)
		}
		if calls != i {
			t.Fatalf("after %d checks echoURL was called %d times", i, calls)
		}
	}
}

func TestCheckPassesTheInterfaceToTheClientBuilder(t *testing.T) {
	srv, _ := echo(t, http.StatusOK, "203.0.113.24")
	var got string
	c := NewWithClient(
		func() string { return srv.URL },
		func(iface string) *http.Client { got = iface; return srv.Client() },
	)
	if _, err := c.Check(context.Background(), "eth7"); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if got != "eth7" {
		t.Errorf("client builder got %q, want eth7", got)
	}
}

func TestCheckNilClientIsAnErrorNotAPanic(t *testing.T) {
	c := NewWithClient(
		func() string { return "http://example.invalid/" },
		func(string) *http.Client { return nil },
	)
	if _, err := c.Check(context.Background(), "eth1"); err == nil {
		t.Fatal("Check succeeded with a nil client")
	}
}

func ip(s string) netip.Addr { return netip.MustParseAddr(s) }

func TestFindDuplicates(t *testing.T) {
	a, b := ip("203.0.113.24"), ip("198.51.100.7")
	cases := []struct {
		name string
		in   map[int64]netip.Addr
		want map[int64]int64
	}{
		{"none", map[int64]netip.Addr{1: a, 2: b}, map[int64]int64{}},
		{"empty", map[int64]netip.Addr{}, map[int64]int64{}},
		{"nil", nil, map[int64]int64{}},
		{"2 and 3 share", map[int64]netip.Addr{1: a, 2: b, 3: b}, map[int64]int64{3: 2}},
		{"4 and 9 share", map[int64]netip.Addr{9: a, 4: a}, map[int64]int64{9: 4}},
		{"three share, lowest owns", map[int64]netip.Addr{7: a, 2: a, 5: a}, map[int64]int64{5: 2, 7: 2}},
		{"two groups", map[int64]netip.Addr{1: a, 2: b, 3: a, 4: b}, map[int64]int64{3: 1, 4: 2}},
		{"zero addresses are not duplicates", map[int64]netip.Addr{1: {}, 2: {}}, map[int64]int64{}},
		{"zeros beside a real duplicate", map[int64]netip.Addr{1: {}, 2: a, 3: {}, 4: a}, map[int64]int64{4: 2}},
		{"mapped form equals plain form", map[int64]netip.Addr{1: a, 2: netip.AddrFrom16(a.As16())}, map[int64]int64{2: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FindDuplicates(tc.in)
			if got == nil {
				t.Fatal("FindDuplicates returned a nil map")
			}
			if len(got) != len(tc.want) {
				t.Fatalf("FindDuplicates = %v, want %v", got, tc.want)
			}
			for id, owner := range tc.want {
				if got[id] != owner {
					t.Fatalf("FindDuplicates = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestFindDuplicatesIsDeterministic(t *testing.T) {
	a := ip("203.0.113.24")
	ids := []int64{12, 3, 40, 7, 5, 31, 2, 19}
	want := map[int64]int64{}
	for _, id := range ids {
		if id != 2 {
			want[id] = 2
		}
	}
	// Go randomises map iteration, so 50 fresh maps with a different insertion
	// order each time exercise different visiting orders.
	for round := 0; round < 50; round++ {
		in := make(map[int64]netip.Addr)
		for i := range ids {
			in[ids[(i+round)%len(ids)]] = a
		}
		got := FindDuplicates(in)
		if len(got) != len(want) {
			t.Fatalf("round %d: FindDuplicates = %v, want %v", round, got, want)
		}
		for id, owner := range want {
			if got[id] != owner {
				t.Fatalf("round %d: FindDuplicates = %v, want %v", round, got, want)
			}
		}
	}
}

func TestFindDuplicatesLeavesInputAlone(t *testing.T) {
	a := ip("203.0.113.24")
	in := map[int64]netip.Addr{1: a, 2: a}
	FindDuplicates(in)
	if len(in) != 2 || in[1] != a || in[2] != a {
		t.Errorf("input changed: %v", in)
	}
}
