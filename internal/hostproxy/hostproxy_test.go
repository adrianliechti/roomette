package hostproxy

import (
	"fmt"
	"slices"
	"testing"
)

func TestScutilProxies(t *testing.T) {
	out := `<dictionary> {
  ExceptionsList : <array> {
    0 : *.local
    1 : 169.254/16
    2 : intranet.corp.example
  }
  FTPPassive : 1
  HTTPEnable : 1
  HTTPPort : 8080
  HTTPProxy : proxy.corp.example
  HTTPSEnable : 1
  HTTPSPort : 8443
  HTTPSProxy : 127.0.0.1
  ProxyAutoConfigEnable : 0
  SOCKSEnable : 0
}
`
	p := scutil(out)
	if p.Server("http") != "http://proxy.corp.example:8080" || p.Server("https") != "http://127.0.0.1:8443" || p.Server("ftp") != "" {
		t.Errorf("servers: %q", p.servers)
	}
	if !slices.Equal(p.Bypass, []string{".local", "169.254.0.0/16", "intranet.corp.example"}) {
		t.Errorf("exceptions: %q", p.Bypass)
	}
	if p := scutil("<dictionary> {\n  HTTPEnable : 0\n  HTTPProxy : off.example\n}\n"); p.Any() {
		t.Errorf("a proxy that is off: %q", p.servers)
	}
	// The settings of one network service are not the system's: neither
	// its proxy server where the system has none, nor its having none.
	scoped := "  __SCOPED__ : <dictionary> {\n    utun4 : <dictionary> {\n      ExceptionsList : <array> {\n        0 : *.vpn.example\n      }\n" +
		"      HTTPEnable : %d\n      HTTPPort : 3128\n      HTTPProxy : proxy.vpn.example\n    }\n  }\n}\n"
	p = scutil("<dictionary> {\n  ExceptionsList : <array> {\n    0 : *.local\n  }\n  HTTPEnable : 0\n" + fmt.Sprintf(scoped, 1))
	if p.Any() || !slices.Equal(p.Bypass, []string{".local"}) {
		t.Errorf("a service's proxy taken for the system's: %q, exceptions %q", p.servers, p.Bypass)
	}
	p = scutil("<dictionary> {\n  HTTPEnable : 1\n  HTTPPort : 8080\n  HTTPProxy : proxy.corp.example\n" + fmt.Sprintf(scoped, 0))
	if p.Server("http") != "http://proxy.corp.example:8080" || len(p.Bypass) != 0 {
		t.Errorf("the system's proxy lost to a service's settings: %q, exceptions %q", p.servers, p.Bypass)
	}
}

func TestWininetProxies(t *testing.T) {
	p := wininet("proxy.corp.example:8080", "<local>;*.corp.example;10.*;192.168.*.*")
	for _, k := range []string{"http", "https", "ftp"} {
		if p.Server(k) != "http://proxy.corp.example:8080" {
			t.Errorf("%s: %q", k, p.Server(k))
		}
	}
	if !slices.Equal(p.Bypass, []string{"", ".corp.example", "10.0.0.0/8", "192.168.0.0/16"}) {
		t.Errorf("exceptions: %q", p.Bypass)
	}
	p = wininet("http=web.example:80;https=https://secure.example:443;socks=s.example:1080", "")
	if p.Server("http") != "http://web.example:80" || p.Server("https") != "https://secure.example:443" || p.Server("ftp") != "" || p.Server("all") != "" {
		t.Errorf("servers: %q", p.servers)
	}
}

func TestBypassEntry(t *testing.T) {
	for in, want := range map[string]string{
		"*.example.com": ".example.com", "example.com": "example.com", "10.*": "10.0.0.0/8",
		"172.16/12": "172.16.0.0/12", "fd00::/8": "fd00::/8", "10.0.0.1": "10.0.0.1",
		"<local>": "", "*": "", "a*.example": "", "300.*": "", "10.*/40": "",
	} {
		if got := bypassEntry(in); got != want {
			t.Errorf("bypassEntry(%q) = %q, want %q", in, got, want)
		}
	}
}
