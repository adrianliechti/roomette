// Package hostcpu says which optional features of a guest's CPU the host's
// CPU has itself, for accelerators that run user code on it directly.
package hostcpu

import (
	"github.com/adrianliechti/roomette/internal/a64"
	"golang.org/x/sys/unix"
)

// features pairs macOS's names with the bits of Linux's AT_HWCAP, and of
// AT_HWCAP2 32 higher.
var features = [...]struct {
	name string
	bits uint64
}{
	{"FEAT_AES", 1 << 3}, {"FEAT_PMULL", 1 << 4}, {"FEAT_SHA1", 1 << 5}, {"FEAT_SHA256", 1 << 6},
	{"FEAT_CRC32", 1 << 7}, {"FEAT_LSE", 1 << 8}, {"FEAT_FP16", 3 << 9}, {"FEAT_RDM", 1 << 12},
	{"FEAT_JSCVT", 1 << 13}, {"FEAT_FCMA", 1 << 14}, {"FEAT_LRCPC", 1 << 15}, {"FEAT_DPB", 1 << 16},
	{"FEAT_SHA3", 1 << 17}, {"FEAT_DotProd", 1 << 20}, {"FEAT_SHA512", 1 << 21}, {"FEAT_FHM", 1 << 23},
	{"FEAT_DIT", 1 << 24}, {"FEAT_LSE2", 1 << 25}, {"FEAT_LRCPC2", 1 << 26}, {"FEAT_FlagM", 1 << 27},
	{"FEAT_SB", 1 << 29}, {"FEAT_PAuth", 3 << 30},
	{"FEAT_DPB2", 1 << (32 + 0)}, {"FEAT_FlagM2", 1 << (32 + 7)}, {"FEAT_FRINTTS", 1 << (32 + 8)},
	{"FEAT_BF16", 1 << (32 + 14)}, {"FEAT_AFP", 1 << (32 + 20)},
}

// Features returns the subset of KW_ISA_* bits that user code can use on
// this CPU, as macOS names them. One that this macOS does not know is left
// out.
func Features(offered uint64) uint64 {
	var caps uint64
	for _, f := range features {
		if v, err := unix.SysctlUint32("hw.optional.arm." + f.name); err == nil && v != 0 {
			caps |= f.bits
		}
	}
	return offered & a64.FromHWCAP(caps&(1<<32-1), caps>>32)
}
