//go:build !amd64 && !arm64

package host

import "sync/atomic"

var fenceWord atomic.Uint32

// fence: Go's atomic operations, which are sequentially consistent.
func fence() { fenceWord.Add(1) }

func pause() {}
