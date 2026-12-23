// Package hostcpu says which optional features of a guest's CPU the host's
// CPU has itself, for accelerators that run user code on it directly.
package hostcpu

import "github.com/adrianliechti/roomette/internal/x64"

// Features returns the subset of KW_X64_ISA_* bits that user code can use
// on this CPU. A program that asks its CPU does so with CPUID, which an
// accelerator may be unable to change.
func Features(offered uint64) uint64 { return offered & x64.HostISA() }
