//go:build !linux || (!amd64 && !arm64)

// Package kvm runs Linux user code on the CPU with the host's KVM, on Linux
// hosts with an ARM64 or AMD64 CPU.
package kvm

import (
	"context"
	"fmt"
	"runtime"

	"github.com/adrianliechti/roomette/accel"
)

// Open reports accel.ErrUnavailable on this host.
func Open(ctx context.Context, cfg accel.Config) (accel.VM, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("kvm: %s/%s: %w", runtime.GOOS, runtime.GOARCH, accel.ErrUnavailable)
}
