//go:build linux && (amd64 || arm64)

// Package kvm runs Linux user code on the CPU with the host's KVM, on Linux
// hosts with an ARM64 or AMD64 CPU. See accel/internal/vmm for how.
package kvm

import (
	"context"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/accel/internal/vmm"
)

// Open implements accel.Backend for one CPU of the host's architecture.
func Open(ctx context.Context, cfg accel.Config) (accel.VM, error) { return vmm.Open(ctx, cfg) }
