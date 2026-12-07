package roomette

import (
	"bufio"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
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
	var p proxySettings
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
			if p.server(kind) == "" || name == lower {
				p.set(kind, value)
			}
		case "no_proxy":
			if name == lower || p.bypass == nil {
				p.bypass = splitList(value, ",")
			}
		}
	}
	if !p.any() {
		p = systemProxies()
	}
	if !p.any() {
		return nil
	}
	var env []string
	for _, kind := range proxyKinds {
		if v := p.server(kind); v != "" {
			v = guestProxy(v)
			env = append(env, kind+"_proxy="+v, strings.ToUpper(kind)+"_PROXY="+v)
		}
	}
	// A list of * alone bypasses the servers for every host.
	list := []string{"*"}
	if !slices.Contains(p.bypass, "*") {
		list = nil
		for _, b := range append(p.bypass, "localhost", "127.0.0.1", "::1", GuestIP, GuestIPv6, GatewayIP, GatewayIPv6, HostIP, HostIPv6,
			"host.containers.internal", "host.docker.internal") {
			if b != "" && !slices.Contains(list, b) {
				list = append(list, b)
			}
		}
	}
	return append(env, "no_proxy="+strings.Join(list, ","), "NO_PROXY="+strings.Join(list, ","))
}

var proxyKinds = []string{"http", "https", "ftp", "all"}

// proxySettings are proxy servers by kind (http, https, ftp, all), and the
// hosts and networks that bypass them.
type proxySettings struct {
	servers [4]string
	bypass  []string
}

func (p proxySettings) server(kind string) string { return p.servers[slices.Index(proxyKinds, kind)] }
func (p *proxySettings) set(kind, v string)       { p.servers[slices.Index(proxyKinds, kind)] = v }

func (p proxySettings) any() bool {
	for _, s := range p.servers {
		if s != "" {
			return true
		}
	}
	return false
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

// scutilProxies reads the output of macOS's scutil --proxy: the proxy
// servers that are on, and the exceptions. They are the keys of the
// outermost dictionary. One inside it, __SCOPED__, has the settings of
// single network services, a VPN's say, which are not the system's.
func scutilProxies(out string) proxySettings {
	keys := map[string]string{}
	var p proxySettings
	depth, exceptions := 0, false
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		key, value, ok := strings.Cut(line, " : ")
		switch {
		case line == "}":
			depth--
			exceptions = exceptions && depth > 1
		case strings.HasSuffix(line, "{"):
			depth++
			exceptions = depth == 2 && key == "ExceptionsList"
		case !ok:
		case exceptions:
			p.bypass = append(p.bypass, bypassEntry(value))
		case depth == 1:
			keys[key] = value
		}
	}
	for kind, prefix := range map[string]string{"http": "HTTP", "https": "HTTPS", "ftp": "FTP"} {
		host, port := keys[prefix+"Proxy"], keys[prefix+"Port"]
		if keys[prefix+"Enable"] == "1" && host != "" {
			if _, err := strconv.Atoi(port); err == nil {
				host = net.JoinHostPort(host, port)
			}
			p.set(kind, "http://"+host)
		}
	}
	return p
}

// wininetProxies reads Windows' settings of a proxy server, ProxyServer and
// ProxyOverride: one server for every protocol, or a list such as
// http=HOST:PORT;https=HOST:PORT, and the exceptions, separated by
// semicolons.
func wininetProxies(server, override string) proxySettings {
	var p proxySettings
	for _, entry := range splitList(server, ";") {
		kind, value, ok := strings.Cut(entry, "=")
		if !ok {
			for _, k := range []string{"http", "https", "ftp"} {
				p.set(k, proxyURL(entry))
			}
			continue
		}
		switch kind = strings.ToLower(strings.TrimSpace(kind)); kind {
		case "http", "https", "ftp":
			p.set(kind, proxyURL(value))
		}
	}
	for _, e := range splitList(override, ";") {
		p.bypass = append(p.bypass, bypassEntry(e))
	}
	return p
}

func proxyURL(server string) string {
	if server = strings.TrimSpace(server); server == "" || strings.Contains(server, "://") {
		return server
	}
	return "http://" + server
}

// bypassEntry is an exception of macOS's or Windows' settings in no_proxy's
// form, or "" for one that it has no form for: *.example.com becomes
// .example.com, 10.* and 169.254/16 become 10.0.0.0/8 and 169.254.0.0/16, and
// Windows' <local> (names without a dot) is left out.
func bypassEntry(e string) string {
	e = strings.TrimSpace(e)
	if strings.HasPrefix(e, "<") || e == "" {
		return ""
	}
	if _, _, err := net.ParseCIDR(e); err == nil {
		return e
	}
	if rest, ok := strings.CutPrefix(e, "*."); ok && !strings.Contains(rest, "*") {
		return "." + rest
	}
	// An IPv4 prefix: 10.*, 192.168.*.*, 169.254/16.
	prefix, bits, hasBits := strings.Cut(e, "/")
	stars := strings.Contains(prefix, "*")
	parts := strings.Split(prefix, ".")
	for len(parts) > 0 && parts[len(parts)-1] == "*" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 0 && len(parts) <= 4 && stars != hasBits {
		octets := make([]string, 4)
		for i := range octets {
			octets[i] = "0"
			if i < len(parts) {
				if n, err := strconv.Atoi(parts[i]); err != nil || n < 0 || n > 255 {
					return ""
				} else {
					octets[i] = strconv.Itoa(n)
				}
			}
		}
		if !hasBits {
			bits = strconv.Itoa(8 * len(parts))
		}
		if n, err := strconv.Atoi(bits); err != nil || n < 0 || n > 32 {
			return ""
		}
		return strings.Join(octets, ".") + "/" + bits
	}
	if strings.Contains(e, "*") {
		return ""
	}
	return e
}

func splitList(s, sep string) []string {
	var out []string
	for _, e := range strings.Split(s, sep) {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}
