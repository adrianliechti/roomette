package roomette

import (
	"errors"
	"net"
	"syscall"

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

// datagramRefused is whether a UDP socket's error says that the port which
// it last sent to has no socket: the host's answer to the datagram, which
// Windows reports as a connection that was reset.
func datagramRefused(err error) bool {
	return errors.Is(err, windows.WSAECONNRESET) || errors.Is(err, windows.WSAECONNREFUSED)
}
