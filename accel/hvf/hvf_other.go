//go:build !darwin || !arm64

// Package hvf runs Linux user code on the CPU with Hypervisor.framework, on
// Macs with Apple silicon.
package hvf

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
	return nil, fmt.Errorf("hvf: %s/%s: %w", runtime.GOOS, runtime.GOARCH, accel.ErrUnavailable)
}
