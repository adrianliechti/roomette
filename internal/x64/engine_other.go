//go:build !amd64 && !arm64

package x64

import "github.com/adrianliechti/roomette/internal/host"

// Hosts without a translator run x86-64 guests on the interpreter alone.
type engine struct {
	stats   Stats
	timed   bool
	pending bool
	gate    *host.Gate
}

const maxBlock = 64

func newEngine(*CPU) *engine                { return nil }
func (*engine) close()                      {}
func (*engine) trim()                       {}
func (*engine) ready() bool                 { return false }
func (*engine) flush(uint64, uint64)        {}
func (*engine) stored([]byte) bool          { return false }
func (*engine) changed([]byte) bool         { return false }
func (*engine) recheck()                    {}
func (*engine) shut([]byte)                 {}
func (*engine) usable(*registers) bool      { return false }
func (*engine) space(uint64, uint64)        {}
func (*engine) run(*uint64, *uint32) uint64 { return 1 }
func (*engine) native() (uintptr, uintptr)  { return 0, 0 }

func (*engine) flushSpace(base, pgd, start, end uint64) {}

func (*engine) renew() {}
func hidesV4() bool    { return false }

// hostV4ISA: no host but an x86-64 one with AVX-512 has guests offered
// x86-64-v4 (SupportedISA).
func hostV4ISA() uint64 { return 0 }
