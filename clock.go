//go:build arm64 || amd64

package roomette

import (
	"context"
	"time"
)

// The kernel's wall clock is the host's at boot, and then runs on with the
// counter, the host's monotonic clock (machine.monotonic). The host's own
// wall clock moves against the counter where the host sleeps, as macOS and
// Linux stop that clock meanwhile, and where the host's clock is set: the
// host then raises irqClock (WASM_IRQ_CLOCK), and the kernel sets its wall
// clock to the host's. The host looks every clockPoll, and tells the
// kernel once the two clocks moved clockStep apart since it last did:
// after the host wakes, the guest's clock is right again within a second.
const (
	irqClock  = 1 << 12
	clockPoll = time.Second
	clockStep = 100 * time.Millisecond
)

// wallClock is the host's wall clock in nanoseconds since 1970, which the
// kernel reads: a variable for the tests.
var wallClock = func() int64 { return time.Now().UnixNano() }

// earlyIRQs are interrupts that Run raises on the first CPU before the
// kernel starts, for the tests: one that comes before its driver has a
// handler, as irqClock does from a host that slept while the kernel booted.
var earlyIRQs uint32

// drift is how far the host's wall clock is ahead of the counter, from
// where the two started.
func (m *machine) drift() time.Duration {
	return time.Duration(wallClock() - int64(m.monotonic()))
}

// watchClock interrupts the kernel's first CPU whenever the host's wall
// clock moved clockStep against the counter since the last time, until ctx
// ends.
func (m *machine) watchClock(ctx context.Context) {
	tick := time.NewTicker(clockPoll)
	defer tick.Stop()
	told := m.drift()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if d := m.drift(); (d - told).Abs() >= clockStep {
			told = d
			m.interruptFirst(irqClock)
		}
	}
}
