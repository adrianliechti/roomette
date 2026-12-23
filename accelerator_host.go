//go:build accel && ((darwin && arm64) || (linux && (amd64 || arm64)))

package roomette

import "github.com/adrianliechti/roomette/accel/auto"

// defaultAccelerator is what a nil Config.Accelerator selects: with the
// build tag accel the backend that the host has.
var defaultAccelerator = auto.Open
