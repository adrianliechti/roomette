package capybara

import "github.com/adrianliechti/roomette/internal/x64"

// Programs may switch if CPUID leaves them, so that the interpreter answers it
// as the translator does, and if the CPU has all the features that the
// translator takes for granted. Capybara answers reads of the clock.
func canSwitch(features uint64) bool {
	bits, _, errno := shadowCall(shadowFeatures, 0, 0, 0, 0, 0)
	return errno == 0 && bits&hidesCPUID != 0 && x64.Translatable(features)
}
