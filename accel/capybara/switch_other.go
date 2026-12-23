//go:build !arm64

package capybara

// On AMD64 programs read the CPUID of the machine, which user mode always
// may, and not the translator's.
func canSwitch() bool { return false }
