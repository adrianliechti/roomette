package hostproxy

import "os/exec"

// System are the proxy servers of macOS's network settings, which
// scutil reports for the network in use.
func System() Settings {
	out, err := exec.Command("/usr/sbin/scutil", "--proxy").Output()
	if err != nil {
		return Settings{}
	}
	return scutil(string(out))
}
