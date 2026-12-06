//go:build !windows

package roomette

import "gvisor.dev/gvisor/pkg/tcpip"

// networkClock is the clock of the network's TCP: the stack's own.
func networkClock() tcpip.Clock { return nil }
