//go:build !(hvf && darwin && arm64) && !((kvm || capybara) && linux && (amd64 || arm64))

package roomette

import "github.com/adrianliechti/roomette/accel"

// defaultAccelerator is what a nil Config.Accelerator selects: nothing,
// without one of the tags hvf, kvm and capybara for this system.
var defaultAccelerator accel.Backend
