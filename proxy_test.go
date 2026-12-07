package roomette

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The host's proxy servers reach the guest in both spellings, one on the
// host's loopback at HostIP, and no_proxy names what only the guest reaches.
func TestProxies(t *testing.T) {
	got := Proxies([]string{
		"HTTP_PROXY=http://upper.example:1", "http_proxy=http://127.0.0.1:3128",
		"HTTPS_PROXY=localhost:8080", "no_proxy=.corp.example", "NO_PROXY=ignored",
		"TERM=xterm", "ftp_proxy=",
	})
	want := []string{
		"http_proxy=http://" + HostIP + ":3128", "HTTP_PROXY=http://" + HostIP + ":3128",
		"https_proxy=" + HostIP + ":8080", "HTTPS_PROXY=" + HostIP + ":8080",
	}
	if !slices.Equal(got[:4], want) || len(got) != 6 {
		t.Fatalf("got %q\nwant %q and no_proxy", got, want)
	}
	noProxy := strings.TrimPrefix(got[4], "no_proxy=")
	if got[5] != "NO_PROXY="+noProxy || !strings.HasPrefix(noProxy, ".corp.example,localhost,") ||
		!strings.Contains(noProxy, ","+HostIP+",") || !strings.HasSuffix(noProxy, ",host.docker.internal") {
		t.Fatalf("no_proxy: %q", got[4:])
	}
	if got := Proxies([]string{"https_proxy=http://proxy.example:1", "NO_PROXY=a.example, *"}); got[3] != "NO_PROXY=*" {
		t.Errorf("no_proxy of *: %q", got)
	}
	if got := guestProxy("http://user:secret@[::1]:3128/"); got != "http://user:secret@"+HostIP+":3128/" {
		t.Errorf("guestProxy: %q", got)
	}
	if got := guestProxy("http://LocalHost.:3128"); got != "http://"+HostIP+":3128" {
		t.Errorf("guestProxy: %q", got)
	}
	if got := guestProxy("http://proxy.corp.example:8080"); got != "http://proxy.corp.example:8080" {
		t.Errorf("guestProxy: %q", got)
	}
	if got := Proxies([]string{"no_proxy=example.com", "PATH=/bin"}); got != nil && !systemProxies().any() {
		t.Errorf("without a proxy server: %q", got)
	}
}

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
	p := scutilProxies(out)
	if p.server("http") != "http://proxy.corp.example:8080" || p.server("https") != "http://127.0.0.1:8443" || p.server("ftp") != "" {
		t.Errorf("servers: %q", p.servers)
	}
	if !slices.Equal(p.bypass, []string{".local", "169.254.0.0/16", "intranet.corp.example"}) {
		t.Errorf("exceptions: %q", p.bypass)
	}
	if p := scutilProxies("<dictionary> {\n  HTTPEnable : 0\n  HTTPProxy : off.example\n}\n"); p.any() {
		t.Errorf("a proxy that is off: %q", p.servers)
	}
	// The settings of one network service are not the system's: neither
	// its proxy server where the system has none, nor its having none.
	scoped := "  __SCOPED__ : <dictionary> {\n    utun4 : <dictionary> {\n      ExceptionsList : <array> {\n        0 : *.vpn.example\n      }\n" +
		"      HTTPEnable : %d\n      HTTPPort : 3128\n      HTTPProxy : proxy.vpn.example\n    }\n  }\n}\n"
	p = scutilProxies("<dictionary> {\n  ExceptionsList : <array> {\n    0 : *.local\n  }\n  HTTPEnable : 0\n" + fmt.Sprintf(scoped, 1))
	if p.any() || !slices.Equal(p.bypass, []string{".local"}) {
		t.Errorf("a service's proxy taken for the system's: %q, exceptions %q", p.servers, p.bypass)
	}
	p = scutilProxies("<dictionary> {\n  HTTPEnable : 1\n  HTTPPort : 8080\n  HTTPProxy : proxy.corp.example\n" + fmt.Sprintf(scoped, 0))
	if p.server("http") != "http://proxy.corp.example:8080" || len(p.bypass) != 0 {
		t.Errorf("the system's proxy lost to a service's settings: %q, exceptions %q", p.servers, p.bypass)
	}
}

func TestWininetProxies(t *testing.T) {
	p := wininetProxies("proxy.corp.example:8080", "<local>;*.corp.example;10.*;192.168.*.*")
	for _, k := range []string{"http", "https", "ftp"} {
		if p.server(k) != "http://proxy.corp.example:8080" {
			t.Errorf("%s: %q", k, p.server(k))
		}
	}
	if !slices.Equal(p.bypass, []string{"", ".corp.example", "10.0.0.0/8", "192.168.0.0/16"}) {
		t.Errorf("exceptions: %q", p.bypass)
	}
	p = wininetProxies("http=web.example:80;https=https://secure.example:443;socks=s.example:1080", "")
	if p.server("http") != "http://web.example:80" || p.server("https") != "https://secure.example:443" || p.server("ftp") != "" || p.server("all") != "" {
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
