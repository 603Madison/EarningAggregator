// Package ipcheck asks an IP-echo service what public address a connection
// presents to the internet, with the request pinned to that connection's
// interface. The dashboard shows the answer, and the reconciler refuses to
// start a second device on an address another connection already uses.
//
// Every failure (an HTML page, an error status, an empty or oversized body, a
// private or loopback address, a stall) is an error and a zero Result. The
// caller treats that as "unknown": never a duplicate, never a reason to start
// or stop a device.
package ipcheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	// ErrBadResponse means the echo answered, but not with a usable public
	// IPv4 address: wrong status, a redirect, an empty or oversized body,
	// text that is not an address, or a loopback, private, link-local,
	// unspecified or multicast address.
	ErrBadResponse = errors.New("bad response from IP echo")
	// ErrUnsupported means this OS cannot pin a request to an interface.
	ErrUnsupported = errors.New("per-interface IP check is not supported on this OS")
)

// Timeout is the total time one Check may take, connection and body included.
// It is a variable so tests can shorten it.
var Timeout = 10 * time.Second

// maxBody is the most the echo may send. Longer is a bad response: a real
// answer is at most 15 bytes plus a newline.
const maxBody = 64

// maxQuote is the most of a bad body an error message quotes.
const maxQuote = 40

// Result is one successful check.
type Result struct {
	IP      netip.Addr
	Latency time.Duration // request start until the body was read
}

// Checker finds the public IP seen through one interface.
type Checker interface {
	// Check asks the echo for the public IP of iface. On any error the
	// Result is the zero value.
	Check(ctx context.Context, iface string) (Result, error)
}

type checker struct {
	echoURL func() string
	client  func(iface string) *http.Client
}

// NewWithClient returns a Checker that builds its HTTP client per call with
// client. It is for tests; production uses NewBound. echoURL is called once
// per Check.
func NewWithClient(echoURL func() string, client func(iface string) *http.Client) Checker {
	return &checker{echoURL: echoURL, client: client}
}

func (c *checker) Check(ctx context.Context, iface string) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if c.echoURL == nil || c.client == nil {
		return Result{}, errors.New("ip check is not configured")
	}
	target, err := parseEchoURL(c.echoURL())
	if err != nil {
		return Result{}, err
	}
	base := c.client(iface)
	if base == nil {
		return Result{}, errors.New("ip check has no HTTP client")
	}
	// Work on a copy so a redirect is never followed, whatever client the
	// builder returned: a 3xx is a bad response.
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return Result{}, fmt.Errorf("ip echo request: %w", err)
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("ip echo request: %w", withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("%w: status %d", ErrBadResponse, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return Result{}, fmt.Errorf("ip echo body: %w", err)
	}
	latency := time.Since(start)
	if len(body) > maxBody {
		return Result{}, fmt.Errorf("%w: body longer than %d bytes", ErrBadResponse, maxBody)
	}
	ip, err := parsePublicIPv4(body)
	if err != nil {
		return Result{}, err
	}
	return Result{IP: ip, Latency: latency}, nil
}

// parseEchoURL accepts only an absolute http or https URL with a host.
func parseEchoURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("ip echo URL is not set")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("ip echo URL is not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("ip echo URL must start with http:// or https://")
	}
	if u.Hostname() == "" {
		return "", errors.New("ip echo URL has no host")
	}
	return u.String(), nil
}

// withoutURL drops the request URL that net/http puts in its errors, keeping
// the cause (and so errors.Is) intact.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// parsePublicIPv4 reads the echo's answer. Anything but a public IPv4 address
// is ErrBadResponse; a misbehaving echo that answers 127.0.0.1 for every
// connection must not make them all look like duplicates.
func parsePublicIPv4(body []byte) (netip.Addr, error) {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return netip.Addr{}, fmt.Errorf("%w: empty body", ErrBadResponse)
	}
	addr, err := netip.ParseAddr(text)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("%w: not an IP address: %q", ErrBadResponse, quote(text))
	}
	addr = addr.Unmap()
	if !addr.Is4() || !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return netip.Addr{}, fmt.Errorf("%w: %s is not a public IPv4 address", ErrBadResponse, addr)
	}
	return addr, nil
}

// quote returns at most the first maxQuote bytes of s, with anything outside
// printable ASCII replaced, so an error never carries a whole page.
func quote(s string) string {
	if len(s) > maxQuote {
		s = s[:maxQuote]
	}
	b := []byte(s)
	for i, c := range b {
		if c < 0x20 || c > 0x7e {
			b[i] = '?'
		}
	}
	return string(b)
}

// FindDuplicates maps each connection id whose public IP another connection
// also has to the lowest id among those sharing it, which is the owner of the
// address. The owner itself is not in the result. Zero addresses (unknown)
// are ignored, so an unknown IP is never a duplicate.
func FindDuplicates(ips map[int64]netip.Addr) map[int64]int64 {
	owner := make(map[netip.Addr]int64, len(ips))
	for id, ip := range ips {
		if !ip.IsValid() {
			continue
		}
		ip = ip.Unmap()
		if cur, ok := owner[ip]; !ok || id < cur {
			owner[ip] = id
		}
	}
	dups := make(map[int64]int64)
	for id, ip := range ips {
		if !ip.IsValid() {
			continue
		}
		if o := owner[ip.Unmap()]; o != id {
			dups[id] = o
		}
	}
	return dups
}
