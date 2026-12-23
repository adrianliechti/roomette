//go:build darwin && arm64

// Package hvf runs Linux user code on the CPU with Hypervisor.framework, on
// Macs with Apple silicon. See accel/internal/vmm for how.
//
// macOS gives a virtual machine only to a program that is signed with the
// entitlement com.apple.security.hypervisor, and one at a time to each
// process. Open returns accel.ErrUnavailable without either.
package hvf

import (
	"context"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/accel/internal/vmm"
)

// Open implements accel.Backend for one ARM64 CPU.
func Open(ctx context.Context, cfg accel.Config) (accel.VM, error) { return vmm.Open(ctx, cfg) }
