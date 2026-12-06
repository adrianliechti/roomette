package roomette

import "os/exec"

// systemProxies are the proxy servers of macOS's network settings, which
// scutil reports for the network in use.
func systemProxies() proxySettings {
	out, err := exec.Command("/usr/sbin/scutil", "--proxy").Output()
	if err != nil {
		return proxySettings{}
	}
	return scutilProxies(string(out))
}
