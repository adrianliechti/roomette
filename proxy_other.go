//go:build !darwin && !windows

package roomette

// systemProxies: the system has no settings of proxy servers apart from the
// environment.
func systemProxies() proxySettings { return proxySettings{} }
