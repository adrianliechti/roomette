//go:build !accel || !((darwin && arm64) || (linux && (amd64 || arm64)))

package roomette

import "github.com/adrianliechti/roomette/accel"

// defaultAccelerator is what a nil Config.Accelerator selects: nothing,
// without the build tag accel or on a system that no backend is for.
var defaultAccelerator accel.Backend
