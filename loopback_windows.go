package roomette

import (
	"errors"
	"net"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// soExclusiveAddrUse is SO_EXCLUSIVEADDRUSE of winsock2.h.
const soExclusiveAddrUse = ^windows.SO_REUSEADDR

// loopbackListen opens the guest's ports on the host. Windows gives a port
// of one address to a socket while another program has the port at all
// addresses, and that socket then takes what is sent to the address. With
// SO_EXCLUSIVEADDRUSE it does not: a port that a program of the host has
// is not given twice.
var loopbackListen = net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
	var err error
	if e := c.Control(func(fd uintptr) {
		err = windows.SetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, soExclusiveAddrUse, 1)
	}); e != nil {
		return e
	}
	return err
}}

// sioTCPInitialRTO is SIO_TCP_INITIAL_RTO of mstcpip.h, which takes a
// TCP_INITIAL_RTO_PARAMETERS: the first round-trip time of a connection,
// where 0xffff leaves the system's, and how many times its SYN is sent
// again, where 0xfe is never.
const sioTCPInitialRTO = 0x98000011

// toLoopback opens the guest's connections to the host's loopback.
// Windows takes the refusal of a SYN for a SYN that was lost and sends it
// again, twice, half a second and a second later, so a port that nothing
// has refuses a connection after two seconds. Nothing loses a SYN on the
// loopback: one that is never sent again is refused at once, as on other
// systems. A system that knows no such setting refuses as late as before.
var toLoopback = net.Dialer{Timeout: forwardTimeout, Control: func(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) { synOnce(windows.Handle(fd)) })
}}

// synOnce has a socket that is not connected yet never send its SYN again.
func synOnce(fd windows.Handle) error {
	parameters := struct {
		rtt   uint16
		again uint8
	}{0xffff, 0xfe}
	var n uint32
	return windows.WSAIoctl(fd, sioTCPInitialRTO, (*byte)(unsafe.Pointer(&parameters)), uint32(unsafe.Sizeof(parameters)), nil, 0, &n, nil, 0)
}

// hearRefusals has a UDP socket report that the port which it sent to has
// no socket (SIO_UDP_CONNRESET), as its next read's error. Windows does so
// by itself, and Go turns it off for every UDP socket that it opens there
// (go.dev/issue/5834): without it a read waits for an answer that does not
// come, and so would the guest's program.
func hearRefusals(c *net.UDPConn) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	if e := raw.Control(func(fd uintptr) {
		var n uint32
		on := uint32(1)
		err = windows.WSAIoctl(windows.Handle(fd), windows.SIO_UDP_CONNRESET, (*byte)(unsafe.Pointer(&on)), uint32(unsafe.Sizeof(on)), nil, 0, &n, nil, 0)
	}); e != nil {
		return e
	}
	return err
}

// datagramRefused is whether a UDP socket's error says that the port which
// it last sent to has no socket: the host's answer to the datagram, which
// Windows reports as a connection that was reset.
func datagramRefused(err error) bool {
	return errors.Is(err, windows.WSAECONNRESET) || errors.Is(err, windows.WSAECONNREFUSED)
}
