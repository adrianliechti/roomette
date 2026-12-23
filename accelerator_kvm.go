//go:build kvm && !capybara && linux && (amd64 || arm64)

package roomette

import "github.com/adrianliechti/roomette/accel/kvm"

// defaultAccelerator is what a nil Config.Accelerator selects. The tags
// hvf, kvm and capybara choose it, each on the systems that it is for.
var defaultAccelerator = kvm.Open
