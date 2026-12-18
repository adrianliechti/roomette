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
		if m.waiting() || m.pending() {
			return
		}
	}
}

// poll_oneoff is the kernel idle loop. A device interrupt wakes it even
// when the requested clock timeout has not expired, a finished disk request
// among them, and so does, with idle, another CPU's interrupt for the one
// that is idle: with several CPUs, devices and CPUs alike set a bit in the
// first CPU's word of interrupts and notify it. With one, a device wakes it
// by m.vioWake, of a kernel for several CPUs too.
//
// A single CPU does what it does when it is idle (trim) as it sleeps there,
// and every idleAfter that it sleeps: with several, their waits do it
// (kernel.Instance.WhenIdle).
func (m *machine) poll(ctx context.Context, cpu listener, several bool, trim func(), subs, events, n, count uint64) uint32 {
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
				now = uint64(wallClock())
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
	if m.waiting() {
		m.pollVirtio()
		return 0
	}
	if shortest > 0 {
		if several {
			// Until another CPU or a device sets a bit in the word, which
			// it then notifies, or until the timer. The wait looks for
			// that first where the host has a processor to spare, as the
			// other CPUs' waits do (kernel.Look).
			if m.pending() || cpu.Sleep(m.irq, 0, shortest) {
				return 0
			}
		} else {
			trim()
			// Until a device rings the bell, or Run's end does, or until
			// the timer, to the microsecond where the bell has a futex: the
			// guest's short sleeps end on time (kernel.Bell). And trim
			// every idleAfter meanwhile.
			forever := shortest >= 1<<62
			var deadline time.Time
			if !forever {
				deadline = time.Now().Add(shortest)
			}
			woken := false
			sleep := func() {
				for {
					d := idleAfter
					if !forever {
						left := time.Until(deadline)
						if left <= 0 {
							return
						}
						d = min(d, left)
					}
					rang := m.bell.Wait(d)
					if ctx.Err() != nil {
						runtime.Goexit()
					}
					if rang {
						woken = true
						return
					}
					if forever || time.Until(deadline) > 0 {
						trim()
					}
				}
			}
			if cpu != nil {
				cpu.Asleep(sleep)
			} else {
				sleep()
			}
			if woken {
				m.pollVirtio()
				return 0
			}
		}
	}
	if clock != nil {
		copy(event, clock[:8]) // userdata
		clear(event[8:])
		m.mem.WriteUint32Le(count, 1)
	}
	return 0
}
