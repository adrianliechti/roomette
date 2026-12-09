package kernel

import "time"

// A Look is how long a CPU that is about to wait looks for what it waits
// for before its goroutine sleeps. To wake a goroutine that sleeps takes
// the host tens of microseconds, and what a CPU waits for often comes
// sooner: the other end of a pipe, on another CPU, answers within that
// time. To look takes a processor of the host, so a CPU looks only while
// the host has one to spare, with no more CPUs awake than it has processors
// for Go, and only as long as that has paid: not at all at first, and after
// a wait that ended soon, twice as long as the last time, up to
// LookLongest. A wait that took longer, or that nothing but its time ended,
// has it sleep at once again. It is what KVM does before it halts a guest's
// CPU, for the same reason.
type Look struct{ d time.Duration }

const (
	lookFirst = 10 * time.Microsecond
	// LookLongest is the longest that a CPU looks before it sleeps.
	LookLongest = 200 * time.Microsecond
)

// For is how long to look now.
func (l *Look) For() time.Duration { return l.d }

// Waited tells the Look how long a wait took in all, and whether it found
// what it waited for.
func (l *Look) Waited(d time.Duration, found bool) {
	switch {
	case !found || d > LookLongest:
		l.d = 0
	case d > l.d:
		l.d = min(max(2*l.d, lookFirst), LookLongest)
	}
}
