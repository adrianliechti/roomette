package roomette

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// fakeResolver answers as a host's resolver would, from fixed records.
type fakeResolver struct {
	ips   map[string][]netip.Addr
	names map[string][]string // by address
	txt   map[string][]string
	mx    map[string][]*net.MX
}

func notFound(name string) error {
	return &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

func (f *fakeResolver) LookupNetIP(_ context.Context, network, host string) ([]netip.Addr, error) {
	var out []netip.Addr
	for _, ip := range f.ips[host] {
		if network == "ip" || (network == "ip4") == ip.Is4() {
			out = append(out, ip)
		}
	}
	if len(out) == 0 {
		return nil, notFound(host)
	}
	return out, nil
}
func (f *fakeResolver) LookupCNAME(_ context.Context, host string) (string, error) {
	if _, ok := f.ips[host]; ok {
		return host, nil
	}
	return "", notFound(host)
}
func (f *fakeResolver) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	if r, ok := f.mx[name]; ok {
		return r, nil
	}
	return nil, notFound(name)
}
func (f *fakeResolver) LookupNS(_ context.Context, name string) ([]*net.NS, error) {
	return nil, notFound(name)
}
func (f *fakeResolver) LookupSRV(_ context.Context, _, _, name string) (string, []*net.SRV, error) {
	return "", nil, notFound(name)
}
func (f *fakeResolver) LookupTXT(_ context.Context, name string) ([]string, error) {
	if r, ok := f.txt[name]; ok {
		return r, nil
	}
	return nil, notFound(name)
}
func (f *fakeResolver) LookupAddr(_ context.Context, addr string) ([]string, error) {
	if r, ok := f.names[addr]; ok {
		return r, nil
	}
	return nil, notFound(addr)
}

func query(t *testing.T, d *dnsServer, name string, typ dnsmessage.Type, udpSize int, udp bool) dnsmessage.Message {
	t.Helper()
	q := dnsmessage.Message{Header: dnsmessage.Header{ID: 7, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}}}
	if udpSize > 0 {
		var opt dnsmessage.Resource
		opt.Header.SetEDNS0(udpSize, dnsmessage.RCodeSuccess, false)
		opt.Body = &dnsmessage.OPTResource{}
		q.Additionals = []dnsmessage.Resource{opt}
	}
	b, err := q.Pack()
	if err != nil {
		t.Fatal(err)
	}
	var m dnsmessage.Message
	if err := m.Unpack(d.answer(context.Background(), b, udp)); err != nil {
		t.Fatal(err)
	}
	if m.ID != 7 || !m.Response || len(m.Questions) != 1 {
		t.Fatalf("%s %v: not an answer to the query: %+v", name, typ, m.Header)
	}
	return m
}

func TestDNS(t *testing.T) {
	r := &fakeResolver{
		ips: map[string][]netip.Addr{
			"v4only.example.": {netip.MustParseAddr("192.0.2.10")},
			"both.example.":   {netip.MustParseAddr("192.0.2.11"), netip.MustParseAddr("2001:db8::11")},
		},
		names: map[string][]string{"192.0.2.10": {"v4only.example"}},
		txt:   map[string][]string{"text.example.": {strings.Repeat("x", 300)}},
		mx:    map[string][]*net.MX{"both.example.": {{Host: "mail.example.", Pref: 10}}},
	}
	for i := 0; i < 60; i++ {
		r.ips["many.example."] = append(r.ips["many.example."], netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}))
	}
	d := newDNSServer(r, map[string]netip.Addr{"gateway": netip.MustParseAddr(GatewayIP), "host": netip.MustParseAddr(HostIP)})

	// The gateway's own names, in both of its domains, and nothing else
	// there.
	for _, name := range []string{"host.containers.internal.", "HOST.docker.internal."} {
		m := query(t, d, name, dnsmessage.TypeA, 0, true)
		if m.RCode != dnsmessage.RCodeSuccess || len(m.Answers) != 1 || !m.Authoritative ||
			m.Answers[0].Body.(*dnsmessage.AResource).A != netip.MustParseAddr(HostIP).As4() {
			t.Errorf("%s: %v %+v", name, m.RCode, m.Answers)
		}
	}
	if m := query(t, d, "nobody.containers.internal.", dnsmessage.TypeA, 0, true); m.RCode != dnsmessage.RCodeNameError {
		t.Errorf("an unknown name of the gateway's domain: %v", m.RCode)
	}
	if m := query(t, d, "host.containers.internal.", dnsmessage.TypeAAAA, 0, true); m.RCode != dnsmessage.RCodeSuccess || len(m.Answers) != 0 {
		t.Errorf("the host's name over IPv6: %v %+v", m.RCode, m.Answers)
	}

	// A name with addresses of one family has no records of the other,
	// which is not a name that does not exist.
	if m := query(t, d, "v4only.example.", dnsmessage.TypeAAAA, 0, true); m.RCode != dnsmessage.RCodeSuccess || len(m.Answers) != 0 {
		t.Errorf("AAAA of an IPv4-only name: %v %+v", m.RCode, m.Answers)
	}
	if m := query(t, d, "both.example.", dnsmessage.TypeAAAA, 0, true); len(m.Answers) != 1 ||
		m.Answers[0].Body.(*dnsmessage.AAAAResource).AAAA != netip.MustParseAddr("2001:db8::11").As16() {
		t.Errorf("AAAA: %+v", m.Answers)
	}
	if m := query(t, d, "missing.example.", dnsmessage.TypeA, 0, true); m.RCode != dnsmessage.RCodeNameError {
		t.Errorf("a name that does not exist: %v", m.RCode)
	}
	// A type that the host's resolver has no lookup for.
	if m := query(t, d, "both.example.", dnsmessage.TypeSOA, 0, true); m.RCode != dnsmessage.RCodeSuccess || len(m.Answers) != 0 {
		t.Errorf("SOA of a name that exists: %v %+v", m.RCode, m.Answers)
	}
	if m := query(t, d, "v4only.example.", dnsmessage.TypeMX, 0, true); m.RCode != dnsmessage.RCodeSuccess {
		t.Errorf("MX of a name without one: %v", m.RCode)
	}
	if m := query(t, d, "both.example.", dnsmessage.TypeMX, 0, true); len(m.Answers) != 1 || m.Answers[0].Body.(*dnsmessage.MXResource).MX.String() != "mail.example." {
		t.Errorf("MX: %+v", m.Answers)
	}
	// TXT in strings of 255 bytes at most.
	if m := query(t, d, "text.example.", dnsmessage.TypeTXT, 0, true); len(m.Answers) != 1 ||
		strings.Join(m.Answers[0].Body.(*dnsmessage.TXTResource).TXT, "") != strings.Repeat("x", 300) {
		t.Errorf("TXT: %+v", m.Answers)
	}

	// Reverse lookups: the host's own names, and the host's resolver's.
	if m := query(t, d, "254.127.168.192.in-addr.arpa.", dnsmessage.TypePTR, 0, true); len(m.Answers) != 1 ||
		m.Answers[0].Body.(*dnsmessage.PTRResource).PTR.String() != "host.containers.internal." {
		t.Errorf("PTR of the host: %+v", m.Answers)
	}
	if m := query(t, d, "10.2.0.192.in-addr.arpa.", dnsmessage.TypePTR, 0, true); len(m.Answers) != 1 ||
		m.Answers[0].Body.(*dnsmessage.PTRResource).PTR.String() != "v4only.example." {
		t.Errorf("PTR: %+v", m.Answers)
	}

	// An answer too large for UDP is truncated, unless the guest takes a
	// larger one (EDNS) or asks over TCP.
	if m := query(t, d, "many.example.", dnsmessage.TypeA, 0, true); !m.Truncated || len(m.Answers) != 0 {
		t.Errorf("60 addresses in 512 bytes: truncated %v with %d", m.Truncated, len(m.Answers))
	}
	if m := query(t, d, "many.example.", dnsmessage.TypeA, 1232, true); m.Truncated || len(m.Answers) != 60 {
		t.Errorf("60 addresses with EDNS: truncated %v with %d", m.Truncated, len(m.Answers))
	}
	if m := query(t, d, "many.example.", dnsmessage.TypeA, 0, false); m.Truncated || len(m.Answers) != 60 {
		t.Errorf("60 addresses over TCP: truncated %v with %d", m.Truncated, len(m.Answers))
	}
}

func TestReverseName(t *testing.T) {
	for name, want := range map[string]string{
		"4.3.2.1.in-addr.arpa.": "1.2.3.4",
		"b.a.9.8.7.6.5.0.4.0.0.0.3.0.0.0.2.0.0.0.1.0.0.0.0.0.0.0.1.2.3.4.ip6.arpa.": "4321:0:1:2:3:4:567:89ab",
	} {
		if ip, ok := reverseName(name); !ok || ip != netip.MustParseAddr(want) {
			t.Errorf("%s: %v %v", name, ip, ok)
		}
	}
	for _, name := range []string{"1.2.3.in-addr.arpa.", "300.1.2.3.in-addr.arpa.", "example.com."} {
		if _, ok := reverseName(name); ok {
			t.Errorf("%s is no address", name)
		}
	}
}
