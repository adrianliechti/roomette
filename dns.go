package roomette

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The gateway answers the guests' DNS queries at its addresses, over UDP and
// TCP. It knows the names of the guests that joined the network with one
// (Network.Join). Unless the network is isolated, it uses the host's
// resolver for other names, with the host's hosts file, VPN servers and
// rules for which server answers which domain.
const (
	dnsTTL = 30 // seconds that the guest may keep an answer
	// dnsTimeout is how long the host's resolver has for one query: the
	// guest's resolver asks again after about as long.
	dnsTimeout = 5 * time.Second
	// A UDP answer is at most 512 bytes, or as many as the query says
	// that the guest takes (EDNS), up to the size that avoids fragments
	// on most networks. A larger one is truncated, and the guest asks
	// again over TCP.
	dnsUDPSize    = 512
	dnsMaxUDPSize = 1232
	// dnsInFlight is how many queries the gateway answers at once; the
	// guest's resolver asks again for one that it drops.
	dnsInFlight = 64
)

// A resolver answers for names as the host does: *net.Resolver.
type hostResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
	LookupCNAME(ctx context.Context, host string) (string, error)
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupNS(ctx context.Context, name string) ([]*net.NS, error)
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
	LookupTXT(ctx context.Context, name string) ([]string, error)
	LookupAddr(ctx context.Context, addr string) ([]string, error)
}

// A dnsServer is the gateway's DNS service.
type dnsServer struct {
	mu sync.RWMutex
	// guests are the addresses of the network's guests by their names,
	// full and in lower case, and reverse a name of each by its address.
	// A name has the addresses of every guest that joined with it.
	// +checklocks:mu
	guests map[string][]dnsGuest
	// +checklocks:mu
	reverse  map[netip.Addr]string
	resolver hostResolver
	access   networkAccess
	slots    chan struct{}
}

// A dnsGuest is a guest's two addresses.
type dnsGuest struct{ ip, ip6 netip.Addr }

func newDNSServer(r hostResolver, access networkAccess) *dnsServer {
	return &dnsServer{guests: map[string][]dnsGuest{}, reverse: map[netip.Addr]string{}, resolver: r, access: access, slots: make(chan struct{}, dnsInFlight)}
}

// add has a full name, in lower case, answered with a guest's addresses.
func (d *dnsServer) add(name string, ip, ip6 netip.Addr) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.guests[name] = append(d.guests[name], dnsGuest{ip, ip6})
	for _, a := range []netip.Addr{ip, ip6} {
		if _, ok := d.reverse[a]; !ok {
			d.reverse[a] = name // the first of a guest's names
		}
	}
}

// remove takes back what add did for the guest with an IPv4 address.
func (d *dnsServer) remove(name string, ip netip.Addr) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, g := range d.guests[name] {
		if g.ip != ip {
			continue
		}
		if d.guests[name] = slices.Delete(d.guests[name], i, i+1); len(d.guests[name]) == 0 {
			delete(d.guests, name)
		}
		for _, a := range []netip.Addr{g.ip, g.ip6} {
			if d.reverse[a] == name {
				delete(d.reverse, a)
			}
		}
		return
	}
}

// guest is the addresses of the guests with a name, and whether there are
// any.
func (d *dnsServer) guest(name string) ([]dnsGuest, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	guests, ok := d.guests[name]
	return guests, ok
}

// named is a name of the guest with an address.
func (d *dnsServer) named(ip netip.Addr) (string, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	name, ok := d.reverse[ip]
	return name, ok
}

// serveUDP answers the queries that come to c until c is closed.
func (d *dnsServer) serveUDP(ctx context.Context, c net.PacketConn) {
	buf := make([]byte, 65535)
	for ctx.Err() == nil {
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		select {
		case d.slots <- struct{}{}:
		default:
			continue // too many at once: the guest asks again
		}
		query := bytes.Clone(buf[:n])
		go func() {
			defer func() { <-d.slots }()
			if reply := d.answer(ctx, query, true); reply != nil {
				c.WriteTo(reply, from)
			}
		}()
	}
}

// serveTCP answers the queries of each connection to ln until ln is closed.
func (d *dnsServer) serveTCP(ctx context.Context, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return
			}
			continue
		}
		go d.serveStream(ctx, c)
	}
}

// serveStream answers the queries of one TCP connection, each of which
// begins with its length, as does each answer.
func (d *dnsServer) serveStream(ctx context.Context, c net.Conn) {
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	var size [2]byte
	for {
		c.SetDeadline(time.Now().Add(2 * dnsTimeout))
		if _, err := io.ReadFull(c, size[:]); err != nil {
			return
		}
		query := make([]byte, binary.BigEndian.Uint16(size[:]))
		if _, err := io.ReadFull(c, query); err != nil {
			return
		}
		reply := d.answer(ctx, query, false)
		if reply == nil {
			return
		}
		if _, err := c.Write(binary.BigEndian.AppendUint16(nil, uint16(len(reply)))); err != nil {
			return
		}
		if _, err := c.Write(reply); err != nil {
			return
		}
	}
}

// answer is the reply to a query, or nil for what is no query.
func (d *dnsServer) answer(ctx context.Context, query []byte, udp bool) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(query)
	if err != nil || h.Response {
		return nil
	}
	reply := dnsmessage.Header{ID: h.ID, Response: true, OpCode: h.OpCode, RecursionDesired: h.RecursionDesired, RecursionAvailable: true}
	q, err := p.Question()
	if err != nil {
		reply.RCode = dnsmessage.RCodeFormatError
		return pack(dnsmessage.Message{Header: reply}, 0)
	}
	question := []dnsmessage.Question{q}
	if h.OpCode != 0 {
		reply.RCode = dnsmessage.RCodeNotImplemented
		return pack(dnsmessage.Message{Header: reply, Questions: question}, 0)
	}
	// The guest says in an OPT record of the query how large an answer
	// over UDP it takes, and gets one in the answer.
	size, edns := dnsUDPSize, false
	if p.SkipAllQuestions() == nil && p.SkipAllAnswers() == nil && p.SkipAllAuthorities() == nil {
		for {
			ah, err := p.AdditionalHeader()
			if err != nil {
				break
			}
			if ah.Type == dnsmessage.TypeOPT {
				edns, size = true, min(max(int(ah.Class), dnsUDPSize), dnsMaxUDPSize)
			}
			if p.SkipAdditional() != nil {
				break
			}
		}
	}
	m := dnsmessage.Message{Header: reply, Questions: question}
	lookup, cancel := context.WithTimeout(ctx, dnsTimeout)
	m.Answers, m.RCode = d.resolve(lookup, q)
	cancel()
	_, m.Authoritative = d.guest(strings.ToLower(q.Name.String()))
	if edns {
		var opt dnsmessage.Resource
		opt.Header.SetEDNS0(size, dnsmessage.RCodeSuccess, false)
		opt.Body = &dnsmessage.OPTResource{}
		m.Additionals = []dnsmessage.Resource{opt}
	}
	if !udp {
		size = 65535
	}
	return pack(m, size)
}

// pack is a message in its wire form, truncated to size bytes as the
// protocol has it: without its answers, which the guest asks for again
// over TCP. A size of 0 is no limit.
func pack(m dnsmessage.Message, size int) []byte {
	b, err := m.AppendPack(make([]byte, 0, 512))
	if err != nil {
		m.Answers, m.RCode = nil, dnsmessage.RCodeServerFailure
		b, _ = m.AppendPack(b[:0])
	}
	if size > 0 && len(b) > size {
		m.Answers, m.Truncated = nil, true
		b, _ = m.AppendPack(b[:0])
	}
	return b
}

// resolve finds the records of one question, and says how the lookup
// ended.
func (d *dnsServer) resolve(ctx context.Context, q dnsmessage.Question) ([]dnsmessage.Resource, dnsmessage.RCode) {
	if q.Class != dnsmessage.ClassINET && q.Class != dnsmessage.ClassANY {
		return nil, dnsmessage.RCodeNotImplemented
	}
	name := strings.ToLower(q.Name.String())
	header := dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: dnsmessage.ClassINET, TTL: dnsTTL}
	answer := func(body dnsmessage.ResourceBody) dnsmessage.Resource {
		return dnsmessage.Resource{Header: header, Body: body}
	}

	var answers []dnsmessage.Resource
	var err error
	if guests, ok := d.guest(name); ok {
		// A guest's name has its addresses, and no records of other
		// types; the host is not asked for it.
		for _, g := range guests {
			switch q.Type {
			case dnsmessage.TypeA, dnsmessage.TypeALL:
				header.Type = dnsmessage.TypeA
				answers = append(answers, answer(&dnsmessage.AResource{A: g.ip.As4()}))
			case dnsmessage.TypeAAAA:
				answers = append(answers, answer(&dnsmessage.AAAAResource{AAAA: g.ip6.As16()}))
			}
		}
		return answers, dnsmessage.RCodeSuccess
	}

	// A reverse lookup may still name another guest.
	if d.access.policy == NetworkIsolated && q.Type != dnsmessage.TypePTR {
		return nil, dnsmessage.RCodeNameError
	}
	switch q.Type {
	case dnsmessage.TypeA, dnsmessage.TypeAAAA:
		// Both families at once: a name with addresses of the other
		// family only has no records of this one, which is not a name
		// that does not exist. Some resolvers, musl's among them, give
		// up on a name for one answer that says it does not exist.
		var ips []netip.Addr
		if ips, err = d.resolver.LookupNetIP(ctx, "ip", name); err == nil {
			for _, ip := range ips {
				if !d.access.allows(ip) {
					continue
				}
				switch ip = ip.Unmap(); {
				case ip.Is4() && q.Type == dnsmessage.TypeA:
					answers = append(answers, answer(&dnsmessage.AResource{A: ip.As4()}))
				case ip.Is6() && q.Type == dnsmessage.TypeAAAA:
					answers = append(answers, answer(&dnsmessage.AAAAResource{AAAA: ip.As16()}))
				}
			}
			return answers, dnsmessage.RCodeSuccess
		}
	case dnsmessage.TypePTR:
		ip, ok := reverseName(name)
		if !ok {
			return nil, dnsmessage.RCodeNameError
		}
		if own, ok := d.named(ip); ok {
			n, _ := dnsmessage.NewName(own)
			return []dnsmessage.Resource{answer(&dnsmessage.PTRResource{PTR: n})}, dnsmessage.RCodeSuccess
		}
		if !d.access.allows(ip) {
			return nil, dnsmessage.RCodeNameError
		}
		var names []string
		if names, err = d.resolver.LookupAddr(ctx, ip.String()); err == nil {
			for _, s := range names {
				if n, ok := fqdn(s); ok {
					answers = append(answers, answer(&dnsmessage.PTRResource{PTR: n}))
				}
			}
			return answers, dnsmessage.RCodeSuccess
		}
	case dnsmessage.TypeCNAME:
		var cname string
		if cname, err = d.resolver.LookupCNAME(ctx, name); err == nil {
			if n, ok := fqdn(cname); ok && !strings.EqualFold(n.String(), name) {
				answers = append(answers, answer(&dnsmessage.CNAMEResource{CNAME: n}))
			}
			return answers, dnsmessage.RCodeSuccess
		}
	case dnsmessage.TypeMX:
		var records []*net.MX
		if records, err = d.resolver.LookupMX(ctx, name); err == nil {
			for _, r := range records {
				if n, ok := fqdn(r.Host); ok {
					answers = append(answers, answer(&dnsmessage.MXResource{Pref: r.Pref, MX: n}))
				}
			}
			return answers, dnsmessage.RCodeSuccess
		}
	case dnsmessage.TypeNS:
		var records []*net.NS
		if records, err = d.resolver.LookupNS(ctx, name); err == nil {
			for _, r := range records {
				if n, ok := fqdn(r.Host); ok {
					answers = append(answers, answer(&dnsmessage.NSResource{NS: n}))
				}
			}
			return answers, dnsmessage.RCodeSuccess
		}
	case dnsmessage.TypeSRV:
		var records []*net.SRV
		if _, records, err = d.resolver.LookupSRV(ctx, "", "", name); err == nil {
			for _, r := range records {
				if n, ok := fqdn(r.Target); ok {
					answers = append(answers, answer(&dnsmessage.SRVResource{Priority: r.Priority, Weight: r.Weight, Port: r.Port, Target: n}))
				}
			}
			return answers, dnsmessage.RCodeSuccess
		}
	case dnsmessage.TypeTXT:
		var records []string
		if records, err = d.resolver.LookupTXT(ctx, name); err == nil {
			for _, r := range records {
				answers = append(answers, answer(&dnsmessage.TXTResource{TXT: splitTXT(r)}))
			}
			return answers, dnsmessage.RCodeSuccess
		}
	default:
		// The host's resolver has no lookup for the other types: the
		// guest learns only whether the name exists, which a program
		// that asks for such a record, such as HTTPS, takes as none.
		if _, err = d.resolver.LookupNetIP(ctx, "ip", name); err == nil {
			return nil, dnsmessage.RCodeSuccess
		}
	}
	return nil, d.failed(ctx, name, q.Type, err)
}

// failed is how a lookup that found nothing ended: the name does not
// exist, it has no records of the type, or the host's resolver failed.
func (d *dnsServer) failed(ctx context.Context, name string, typ dnsmessage.Type, err error) dnsmessage.RCode {
	var e *net.DNSError
	if !errors.As(err, &e) || !e.IsNotFound {
		return dnsmessage.RCodeServerFailure
	}
	// Go's resolver says the same for a name without records of a type
	// as for a name that does not exist.
	if typ != dnsmessage.TypeA && typ != dnsmessage.TypeAAAA && typ != dnsmessage.TypePTR && ctx.Err() == nil {
		if _, err := d.resolver.LookupNetIP(ctx, "ip", name); err == nil {
			return dnsmessage.RCodeSuccess
		}
	}
	return dnsmessage.RCodeNameError
}

// fqdn is a name as a message has it, with its final dot.
func fqdn(s string) (dnsmessage.Name, bool) {
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	n, err := dnsmessage.NewName(s)
	return n, err == nil
}

// splitTXT is a TXT record's text in strings of at most 255 bytes each, as
// the record holds it.
func splitTXT(s string) []string {
	var parts []string
	for len(s) > 255 {
		parts = append(parts, s[:255])
		s = s[255:]
	}
	return append(parts, s)
}

// reverseName is the address that a name for reverse lookups stands for:
// d.c.b.a.in-addr.arpa. for a.b.c.d, and the 32 nibbles of an IPv6
// address, last first, in ip6.arpa.
func reverseName(name string) (netip.Addr, bool) {
	if rest, ok := strings.CutSuffix(name, ".in-addr.arpa."); ok {
		labels := strings.Split(rest, ".")
		if len(labels) != 4 {
			return netip.Addr{}, false
		}
		var a [4]byte
		for i, l := range labels {
			v, err := strconv.ParseUint(l, 10, 8)
			if err != nil {
				return netip.Addr{}, false
			}
			a[3-i] = byte(v)
		}
		return netip.AddrFrom4(a), true
	}
	if rest, ok := strings.CutSuffix(name, ".ip6.arpa."); ok {
		labels := strings.Split(rest, ".")
		if len(labels) != 32 {
			return netip.Addr{}, false
		}
		var a [16]byte
		for i, l := range labels {
			v, err := strconv.ParseUint(l, 16, 4)
			if err != nil || len(l) != 1 {
				return netip.Addr{}, false
			}
			at := 31 - i
			a[at/2] |= byte(v) << (4 * (1 - at%2))
		}
		return netip.AddrFrom16(a), true
	}
	return netip.Addr{}, false
}
