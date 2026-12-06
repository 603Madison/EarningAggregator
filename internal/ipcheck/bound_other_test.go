//go:build !linux

package ipcheck

import (
	"context"
	"errors"
	"testing"
)

func TestNewBoundIsUnsupportedOffLinux(t *testing.T) {
	c := NewBound(func() string { return "https://example.com" })
	res, err := c.Check(context.Background(), "eth0")
	if !errors.Is(err, ErrUnsupported) {
		t.Errorf("err = %v, want ErrUnsupported", err)
	}
	if res != (Result{}) {
		t.Errorf("Result = %+v on error, want the zero value", res)
	}
}
