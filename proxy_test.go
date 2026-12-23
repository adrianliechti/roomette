package roomette

import (
	"slices"
	"strings"
	"testing"

	"github.com/adrianliechti/roomette/internal/hostproxy"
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
	if got := Proxies([]string{"no_proxy=example.com", "PATH=/bin"}); got != nil && !hostproxy.System().Any() {
		t.Errorf("without a proxy server: %q", got)
	}
}
