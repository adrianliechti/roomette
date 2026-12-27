package roomette

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adrianliechti/roomette/vsock"
)

// The guest's loopback, shared with the host's (Config.Loopback): on either
// side, a port of localhost is the program of that side that takes it, and
// the other side's where there is none.
//
// What the guest sends to its loopback, at a port that nothing in the guest
// takes, the guest's kernel sends to the host's addresses instead (kwbox
// loopback, the programs of loopback.bpf.c), where the network connects it
// to the host's loopback as it does all that the guest sends there. The
// guest needs no list of the host's ports for it, so a port of the host is
// the guest's from the moment it is open, and one that nothing has is
// refused.
//
// What the host sends to its loopback reaches the guest by ports that this
// process opens there, on 127.0.0.1 and ::1: one for each TCP port that a
// program of the guest listens on and each UDP port that one is bound to,
// as the guest reports them, about once a second. A connection to such a
// port is a stream to the guest (AF_VSOCK), which kwbox connects to the
// port on the guest's own loopback: the guest's program has a peer at
// 127.0.0.1 or ::1, as the host's programs have with the guest's.
// A port that a program of the host has already is left to it.
const (
	// The streams between this and kwbox loopback, LOOPBACK_REPORT and
	// LOOPBACK_RELAY of its loopback.c: the host's port for the guest's
	// report, and the guest's port for the host's connections.
	loopbackReport = 0x6b770001
	loopbackRelay  = 0x6b770002
	// loopbackProbe is how long a program of the host may take to accept
	// a connection that asks whether it has a port.
	loopbackProbe = 100 * time.Millisecond
	// loopbackDial is how long the guest may take to accept a stream.
	loopbackDial = 10 * time.Second
)

// A loopback is the host's side of a guest's shared loopback.
type loopback struct {
	ctx     context.Context
	sockets *vsock.Device
	mu      sync.Mutex
	// open are the ports of the guest, TCP's and UDP's, with what this
	// process opened for each on the host: nothing, for a port that the
	// host could not give it.
	// +checklocks:mu
	open  [2]map[uint16]*mirror
	conns sync.WaitGroup
}

// A mirror is a port of the guest on the host's loopback.
type mirror struct {
	closers []io.Closer
	serving sync.WaitGroup
}

func (m *mirror) close() {
	if m == nil {
		return
	}
	for _, c := range m.closers {
		c.Close()
	}
	m.serving.Wait()
}

// shareLoopback serves the guest's report and its ports on the host until
// the returned function is called.
func (n *Network) shareLoopback(ctx context.Context, sockets *vsock.Device) (func(), error) {
	reports, err := sockets.Listen(loopbackReport)
	if err != nil {
		return nil, fmt.Errorf("shared loopback: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	l := &loopback{ctx: ctx, sockets: sockets, open: [2]map[uint16]*mirror{{}, {}}}
	n.loop.Store(l)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := reports.Accept()
			if err != nil {
				return
			}
			stop := context.AfterFunc(ctx, func() { c.Close() })
			l.report(c, n.loopbackIdle)
			stop()
			c.Close()
			// The guest's programs are gone with what reported them.
			l.update([2]map[uint16]bool{}, 0)
		}
	}()
	return func() {
		cancel()
		reports.Close()
		<-done
		n.loop.CompareAndSwap(l, nil)
		l.update([2]map[uint16]bool{}, 0)
		l.conns.Wait()
	}, nil
}

// report reads the guest's ports, a line with all of them whenever they
// change. In "i t22 t8080 u53", i advertises guest-side idle UDP expiry.
func (l *loopback) report(r io.Reader, idle time.Duration) {
	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 64<<10), 1<<20)
	for lines.Scan() {
		want := [2]map[uint16]bool{{}, {}}
		var guestIdle time.Duration
		for _, field := range strings.Fields(lines.Text()) {
			if field == "i" {
				// This guest can tell whether an idle relay is still a socket's peer.
				guestIdle = idle
				continue
			}
			port, err := strconv.ParseUint(field[1:], 10, 16)
			if err != nil || port == 0 {
				continue
			}
			switch field[0] {
			case 't':
				want[0][uint16(port)] = true
			case 'u':
				want[1][uint16(port)] = true
			}
		}
		l.update(want, guestIdle)
	}
	// However the stream ended, the caller closes it and forgets the ports.
	_ = lines.Err()
}

// update opens the ports that the guest has now and closes those that it
// has no more. A port that the host could not give stays so until the
// guest lets go of it: it is not tried at every report.
func (l *loopback) update(want [2]map[uint16]bool, guestIdle time.Duration) {
	var closing []*mirror
	l.mu.Lock()
	for udp, ports := range l.open {
		for port, m := range ports {
			if !want[udp][port] {
				delete(ports, port)
				closing = append(closing, m)
			}
		}
		for port := range want[udp] {
			if _, ok := ports[port]; ok || l.ctx.Err() != nil {
				continue
			}
			if udp == 1 {
				ports[port] = l.datagrams(port, guestIdle)
			} else {
				ports[port] = l.listen(port)
			}
		}
	}
	l.mu.Unlock()
	for _, m := range closing {
		m.close()
	}
}

// mirrored is whether a port of the host's loopback is one that this
// process opened for the guest: what the guest sends to it would come
// back to the guest, whose program for it is gone.
func (l *loopback) mirrored(udp bool, port uint16) bool {
	if l == nil {
		return false
	}
	i := 0
	if udp {
		i = 1
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.open[i][port] != nil
}

// The host's loopback addresses, and what kwbox calls their families.
var loopbackAddresses = [2]struct{ ip, family string }{{"127.0.0.1", "4"}, {"::1", "6"}}

// listen opens a TCP port of the guest on the host's 127.0.0.1 and, where
// the host has it, ::1. It returns nil for a port that a program of the
// host serves, also one bound to all addresses, which some hosts would let
// a port of the loopback alone take the connections from.
func (l *loopback) listen(port uint16) *mirror {
	p := strconv.Itoa(int(port))
	for _, a := range loopbackAddresses {
		if c, err := net.DialTimeout("tcp", net.JoinHostPort(a.ip, p), loopbackProbe); err == nil {
			c.Close()
			return nil
		}
	}
	m := &mirror{}
	for i, a := range loopbackAddresses {
		ln, err := loopbackListen.Listen(l.ctx, "tcp", net.JoinHostPort(a.ip, p))
		if err != nil {
			if i == 0 {
				return nil
			}
			continue
		}
		m.closers = append(m.closers, ln)
		m.serving.Go(func() { l.accept(ln, "t"+a.family+" "+p+"\n") })
	}
	return m
}

// accept serves a port on the host: each connection is a stream to the
// guest that begins with the line which names the port. A connection
// outlives the port, as it would the socket that listened in the guest.
func (l *loopback) accept(ln net.Listener, line string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || l.ctx.Err() != nil {
				return
			}
			continue
		}
		l.conns.Go(func() {
			defer c.Close()
			guest, err := l.stream(line)
			if err != nil {
				return
			}
			defer guest.Close()
			stop := context.AfterFunc(l.ctx, func() { c.Close(); guest.Close() })
			defer stop()
			done := make(chan struct{})
			go func() {
				pipe(guest, c)
				close(done)
			}()
			pipe(c, guest)
			<-done
		})
	}
}

// stream opens a stream to kwbox in the guest for a port of the guest's
// loopback.
func (l *loopback) stream(line string) (*vsock.Conn, error) {
	ctx, cancel := context.WithTimeout(l.ctx, loopbackDial)
	defer cancel()
	c, err := l.sockets.Dial(ctx, loopbackRelay)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(c, line); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// datagrams opens a UDP port of the guest on the host's loopback, or
// returns nil for one that the host does not give.
func (l *loopback) datagrams(port uint16, guestIdle time.Duration) *mirror {
	p := strconv.Itoa(int(port))
	m := &mirror{}
	for i, a := range loopbackAddresses {
		c, err := loopbackListen.ListenPacket(l.ctx, "udp", net.JoinHostPort(a.ip, p))
		if err != nil {
			if i == 0 {
				return nil
			}
			continue
		}
		m.closers = append(m.closers, c)
		line := "u" + a.family + " " + p
		if guestIdle > 0 {
			line += " " + strconv.FormatInt(guestIdle.Milliseconds(), 10)
		}
		m.serving.Go(func() { l.flows(c, line+"\n", guestIdle > 0) })
	}
	return m
}

// flows serves a UDP port on the host: each program that sends to it has a
// stream to the guest of its own, on which a datagram follows its length,
// and which ends with the port. A guest that checks idle streams keeps a
// connected service's peer. With older guests the host expires idle streams.
func (l *loopback) flows(c net.PacketConn, line string, guestExpires bool) {
	type flow struct {
		guest *vsock.Conn
		last  atomic.Int64
	}
	var mu sync.Mutex
	flows := map[string]*flow{}
	defer func() {
		mu.Lock()
		for _, f := range flows {
			f.guest.Close()
		}
		mu.Unlock()
	}()
	buf := make([]byte, 2+65535)
	for {
		k, from, err := c.ReadFrom(buf[2:])
		if err != nil {
			if errors.Is(err, net.ErrClosed) || l.ctx.Err() != nil {
				return
			}
			continue
		}
		key := from.String()
		mu.Lock()
		f := flows[key]
		mu.Unlock()
		if f == nil {
			guest, err := l.stream(line)
			if err != nil {
				continue
			}
			f = &flow{guest: guest}
			if !guestExpires {
				f.last.Store(time.Now().UnixNano())
			}
			mu.Lock()
			flows[key] = f
			mu.Unlock()
			l.conns.Go(func() {
				defer func() {
					mu.Lock()
					if flows[key] == f {
						delete(flows, key)
					}
					mu.Unlock()
					guest.Close()
				}()
				stop := context.AfterFunc(l.ctx, func() { guest.Close() })
				defer stop()
				answer := make([]byte, 2+65535)
				for {
					for have := 0; have < 2; {
						if !guestExpires {
							guest.SetReadDeadline(time.Unix(0, f.last.Load()).Add(udpIdle))
						}
						k, err := guest.Read(answer[have:2])
						have += k
						if err == nil {
							continue
						}
						var timeout net.Error
						if !guestExpires && errors.As(err, &timeout) && timeout.Timeout() && time.Since(time.Unix(0, f.last.Load())) < udpIdle {
							continue // the host's program sent meanwhile
						}
						return
					}
					size := int(binary.BigEndian.Uint16(answer))
					// The rest of a datagram follows its length at once.
					if !guestExpires {
						guest.SetReadDeadline(time.Time{})
					}
					if _, err := io.ReadFull(guest, answer[2:2+size]); err != nil {
						return
					}
					if !guestExpires {
						f.last.Store(time.Now().UnixNano())
					}
					c.WriteTo(answer[2:2+size], from)
				}
			})
		}
		if !guestExpires {
			f.last.Store(time.Now().UnixNano())
		}
		binary.BigEndian.PutUint16(buf, uint16(k))
		// A guest that does not take the datagrams loses the flow, not
		// the port: a part of one would be read as the next one's length.
		f.guest.SetWriteDeadline(time.Now().Add(time.Second))
		if _, err := f.guest.Write(buf[:2+k]); err != nil {
			f.guest.Close()
		}
	}
}
