package roomette

import (
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/adrianliechti/roomette/internal/hostproxy"
)

// Proxies returns the host's proxy servers for the guest's programs, as
// environment variables: http_proxy, https_proxy, ftp_proxy, all_proxy and
// no_proxy, each in lower and in upper case, as programs read one or the
// other. They are those of environ, such as os.Environ(), where it sets any
// of the first four, else the system's: the proxy servers in macOS's or
// Windows' network settings, though not an automatic configuration (PAC).
// Without a proxy server it returns nothing.
//
// A proxy server on the host's loopback is reached at HostIP. no_proxy has
// the host's list and the names and addresses that only the guest can
// reach: its own, the gateway's and the host's.
func Proxies(environ []string) []string {
	var p hostproxy.Settings
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		if value == "" {
			continue
		}
		lower := strings.ToLower(name)
		switch lower {
		case "http_proxy", "https_proxy", "ftp_proxy", "all_proxy":
			// The lower-case name wins, as it does in curl.
			kind := strings.TrimSuffix(lower, "_proxy")
			if p.Server(kind) == "" || name == lower {
				p.Set(kind, value)
			}
		case "no_proxy":
			if name == lower || p.Bypass == nil {
				p.Bypass = hostproxy.SplitList(value, ",")
			}
		}
	}
	if !p.Any() {
		p = hostproxy.System()
	}
	if !p.Any() {
		return nil
	}
	var env []string
	for _, kind := range hostproxy.Kinds {
		if v := p.Server(kind); v != "" {
			v = guestProxy(v)
			env = append(env, kind+"_proxy="+v, strings.ToUpper(kind)+"_PROXY="+v)
		}
	}
	// A list of * alone bypasses the servers for every host.
	list := []string{"*"}
	if !slices.Contains(p.Bypass, "*") {
		list = nil
		for _, b := range append(p.Bypass, "localhost", "127.0.0.1", "::1", GuestIP, GuestIPv6, GatewayIP, GatewayIPv6, HostIP, HostIPv6,
			"host.containers.internal", "host.docker.internal") {
			if b != "" && !slices.Contains(list, b) {
				list = append(list, b)
			}
		}
	}
	return append(env, "no_proxy="+strings.Join(list, ","), "NO_PROXY="+strings.Join(list, ","))
}

// guestProxy is a proxy server's URL as the guest reaches it: on HostIP where
// the host has it on its loopback. A URL may leave out its scheme.
func guestProxy(value string) string {
	raw, bare := value, !strings.Contains(value, "://")
	if bare {
		raw = "http://" + value
	}
	u, err := url.Parse(raw)
	if err != nil {
		return value
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	if ip := net.ParseIP(host); !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
		return value
	}
	port := u.Port()
	u.Host = HostIP
	if port != "" {
		u.Host = net.JoinHostPort(HostIP, port)
	}
	if bare {
		return strings.TrimPrefix(u.String(), "http://")
	}
	return u.String()
}
