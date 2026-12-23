// Package hostcpu says which optional features of a guest's CPU the host's
// CPU has itself, for accelerators that run user code on it directly.
package hostcpu

import (
	"github.com/adrianliechti/roomette/internal/a64"
	"golang.org/x/sys/unix"
)

// Features returns the subset of KW_ISA_* bits that user code can use on
// this CPU. Without the others a program takes the path for an older CPU.
// Offered, each of their instructions would trap to the interpreter, which
// costs a hundred times what an atomic operation does.
func Features(offered uint64) uint64 {
	const (
		atHWCAP  = 16
		atHWCAP2 = 26
	)
	var hwcap, hwcap2 uint64
	auxv, _ := unix.Auxv() // without it, the baseline
	for _, entry := range auxv {
		switch entry[0] {
		case atHWCAP:
			hwcap = uint64(entry[1])
		case atHWCAP2:
			hwcap2 = uint64(entry[1])
		}
	}
	return offered & a64.FromHWCAP(hwcap, hwcap2)
}
