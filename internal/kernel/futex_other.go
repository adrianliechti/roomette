//go:build !linux || (!arm64 && !amd64)

package kernel

import (
	"syscall"
	"time"
)

// Elsewhere an instance waits on a channel (shared.go).
const hasFutex = false

func futexWait(p *uint32, val uint32, d time.Duration) syscall.Errno { return syscall.ENOSYS }

func futexWake(p *uint32, n uint32) uint32 { return 0 }
