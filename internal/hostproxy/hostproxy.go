// Package hostproxy reads the proxy servers of the host's network settings.
// Each system that has such settings has its own System.
package hostproxy

import (
	"bufio"
	"net"
	"slices"
	"strconv"
	"strings"
)

var Kinds = []string{"http", "https", "ftp", "all"}

// Settings are proxy servers by kind (http, https, ftp, all), and the
// hosts and networks that bypass them.
type Settings struct {
	servers [4]string
	Bypass  []string
}

func (p Settings) Server(kind string) string { return p.servers[slices.Index(Kinds, kind)] }
func (p *Settings) Set(kind, v string)       { p.servers[slices.Index(Kinds, kind)] = v }

func (p Settings) Any() bool {
	for _, s := range p.servers {
		if s != "" {
			return true
		}
	}
	return false
}

// scutil reads the output of macOS's scutil --proxy: the proxy
// servers that are on, and the exceptions. They are the keys of the
// outermost dictionary. One inside it, __SCOPED__, has the settings of
// single network services, a VPN's say, which are not the system's.
func scutil(out string) Settings {
	keys := map[string]string{}
	var p Settings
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
			p.Bypass = append(p.Bypass, bypassEntry(value))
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
			p.Set(kind, "http://"+host)
		}
	}
	return p
}

// wininet reads Windows' settings of a proxy server, ProxyServer and
// ProxyOverride: one server for every protocol, or a list such as
// http=HOST:PORT;https=HOST:PORT, and the exceptions, separated by
// semicolons.
func wininet(server, override string) Settings {
	var p Settings
	for _, entry := range SplitList(server, ";") {
		kind, value, ok := strings.Cut(entry, "=")
		if !ok {
			for _, k := range []string{"http", "https", "ftp"} {
				p.Set(k, proxyURL(entry))
			}
			continue
		}
		switch kind = strings.ToLower(strings.TrimSpace(kind)); kind {
		case "http", "https", "ftp":
			p.Set(kind, proxyURL(value))
		}
	}
	for _, e := range SplitList(override, ";") {
		p.Bypass = append(p.Bypass, bypassEntry(e))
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

func SplitList(s, sep string) []string {
	var out []string
	for _, e := range strings.Split(s, sep) {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}
