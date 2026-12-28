//go:build !arm64 && !amd64

package capybara

func canSwitch(uint64) bool { return false }
