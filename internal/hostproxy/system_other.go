//go:build !darwin && !windows

package hostproxy

// System: the system has no settings of proxy servers apart from the
// environment.
func System() Settings { return Settings{} }
