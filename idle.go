//go:build arm64 || amd64

package roomette

import (
	"context"
	"encoding/binary"
	"math"
	"runtime"
	"time"
)

// awaitDisks looks, for at most spin, for a disk's worker to finish a
// request that it has: the kernel's first CPU, which is about to idle, most
// likely waits for it.
func (m *machine) awaitDisks() {
	if !m.spin {
		return
	}
	busy := func() bool {
		for _, d := range m.disks {
			if d.inflight.Load() > 0 {
				return true
			}
		}
		return false
	}
	for start := time.Now(); busy() && time.Since(start) < spin; {
		if m.vio.Waiting() || m.pending() {
			return
		}
	}
}

// poll_oneoff is the kernel idle loop. A device interrupt wakes it even
// when the requested clock timeout has not expired, a finished disk request
// among them, and so does, with idle, another CPU's interrupt for the one
// that is idle: what it notifies the kernel's word of interrupts of.
func (m *machine) poll(ctx context.Context, idle listener, subs, events, n, count uint64) uint32 {
	if n == 0 {
		return wasiInvalid
	}
	subscriptions, ok := m.mem.records(subs, n, 48)
	event, valid := m.mem.Read(events, 32)
	if !ok || !valid || !m.mem.WriteUint32Le(count, 0) {
		return wasiFault
	}
	var clock []byte
	shortest := time.Duration(math.MaxInt64)
	for len(subscriptions) > 0 {
		sub := subscriptions[:48]
		subscriptions = subscriptions[48:]
		if sub[8] != 0 {
			continue
		}
		ns := binary.LittleEndian.Uint64(sub[24:])
		if binary.LittleEndian.Uint16(sub[40:])&1 != 0 {
			now := uint64(time.Since(m.boot))
			if binary.LittleEndian.Uint32(sub[16:]) == 0 {
				now = uint64(time.Now().UnixNano())
			}
			ns -= min(ns, now)
		}
		delay := time.Duration(min(ns, math.MaxInt64))
		if delay <= shortest {
			shortest, clock = delay, sub
		}
	}
	if shortest > 0 {
		m.awaitDisks()
	}
	if m.vio.Waiting() {
		m.pollVirtio()
		return 0
	}
	if shortest > 0 {
		var wake <-chan struct{}
		var start time.Time
		if idle != nil {
			wake = idle.Listen(m.irq)
			defer idle.Unlisten(m.irq)
			if m.pending() {
				return 0
			}
		}
		waited := func(found bool) {
			if !start.IsZero() {
				m.look.Waited(time.Since(start), found)
			}
		}
		// Another CPU may be about to wake this one: look for that first,
		// as the others do (kernel.Look). It sets the word before it
		// notifies, so the word is what to look at: to sleep between the
		// two would be to sleep for nothing.
		if idle != nil && m.spin {
			start = time.Now()
			for look := min(m.look.For(), shortest); len(m.vioWake) == 0 && time.Since(start) < look; {
				if m.pending() {
					waited(true)
					return 0
				}
			}
			shortest -= time.Since(start)
		}
		t := time.NewTimer(shortest)
		defer t.Stop()
		select {
		case <-ctx.Done():
			runtime.Goexit()
		case <-m.vioWake:
			waited(true)
			m.pollVirtio()
			return 0
		case <-wake:
			waited(true)
			return 0
		case <-t.C:
			waited(false)
		}
	}
	if clock != nil {
		copy(event, clock[:8]) // userdata
		clear(event[8:])
		m.mem.WriteUint32Le(count, 1)
	}
	return 0
}
