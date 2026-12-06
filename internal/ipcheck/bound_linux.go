package ipcheck

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"syscall"
)

// maxIfaceLen is the longest interface name the kernel accepts (IFNAMSIZ is
// 16 including the terminating NUL).
const maxIfaceLen = 15

// NewBound returns a Checker whose echo request leaves through the named
// interface: the socket is bound with SO_BINDTODEVICE before it connects.
// Binding needs root or CAP_NET_RAW. echoURL is called once per Check.
//
// Name resolution uses the system resolver, so the lookup of the echo's host
// name may leave by the default line; only the connection to the echo is
// pinned. Use an address in the URL to avoid even that.
func NewBound(echoURL func() string) Checker {
	return boundChecker{inner: NewWithClient(echoURL, newBoundClient)}
}

type boundChecker struct{ inner Checker }

func (b boundChecker) Check(ctx context.Context, iface string) (Result, error) {
	if err := validateIface(iface); err != nil {
		return Result{}, err
	}
	return b.inner.Check(ctx, iface)
}

// validateIface refuses a name the kernel would reject or truncate, before
// any socket is made.
func validateIface(iface string) error {
	switch {
	case iface == "":
		return errors.New("interface name is empty")
	case len(iface) > maxIfaceLen:
		return fmt.Errorf("interface name is longer than %d bytes", maxIfaceLen)
	}
	for i := 0; i < len(iface); i++ {
		if iface[i] == 0 {
			return errors.New("interface name contains a NUL byte")
		}
	}
	return nil
}

// newBoundClient builds a client whose every connection is bound to iface.
// It is IPv4 only (the app is), ignores proxy environment variables (a proxy
// would carry the request out by the default line), and keeps no connection
// alive between checks.
func newBoundClient(iface string) *http.Client {
	dialer := &net.Dialer{
		Timeout: Timeout,
		Control: func(_, _ string, c syscall.RawConn) error {
			var bindErr error
			if err := c.Control(func(fd uintptr) {
				bindErr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, iface)
			}); err != nil {
				return err
			}
			if bindErr != nil {
				return fmt.Errorf("bind to %s: %w", iface, bindErr)
			}
			return nil
		},
	}
	return &http.Client{
		Timeout: Timeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp4", addr)
			},
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: Timeout,
		},
	}
}
