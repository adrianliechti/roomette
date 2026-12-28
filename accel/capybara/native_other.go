//go:build !(linux && amd64)

package capybara

func nativeRun() uintptr { return 0 }
