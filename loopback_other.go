//go:build !windows

package roomette

import (
	"errors"
	"net"
	"syscall"
)

// loopbackListen opens the guest's ports on the host. A port that a
// program of the host has is not given twice.
var loopbackListen net.ListenConfig

// toLoopback opens the guest's connections to the host's loopback, where
// a port that nothing has refuses one at once.
var toLoopback = net.Dialer{Timeout: forwardTimeout}

// datagramRefused is whether a UDP socket's error says that the port which
// it last sent to has no socket: the host's answer to the datagram.
func datagramRefused(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }
