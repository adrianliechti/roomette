//go:build !unix

package a64

import "time"

// threadTime is the processor time of the calling thread, which is not
// measured here.
func threadTime() time.Duration { return 0 }
