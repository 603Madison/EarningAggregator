//go:build !linux

package ipcheck

import "context"

// NewBound returns a Checker whose Check always fails with ErrUnsupported:
// this OS has no SO_BINDTODEVICE, and the service only runs on Linux.
func NewBound(func() string) Checker { return unsupported{} }

type unsupported struct{}

func (unsupported) Check(context.Context, string) (Result, error) {
	return Result{}, ErrUnsupported
}
