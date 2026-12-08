package kernel

import (
	"testing"
	"time"
)

func TestLook(t *testing.T) {
	const us = time.Microsecond
	var l Look
	steps := []struct {
		waited time.Duration
		found  bool
		want   time.Duration
	}{
		{time.Second, true, 0},     // a long wait: no reason to look
		{30 * us, true, lookFirst}, // a short one: look the next time
		{30 * us, true, 20 * us},   // found only after the look: longer
		{30 * us, true, 40 * us},
		{30 * us, true, 40 * us}, // found while it looked: as long again
		{150 * us, true, 80 * us},
		{150 * us, true, 160 * us},
		{190 * us, true, LookLongest},
		{LookLongest, true, LookLongest},
		{50 * us, false, 0}, // nothing but its time ended the wait
		{30 * us, true, lookFirst},
		{LookLongest + us, true, 0}, // found, but too late to look for
	}
	for i, s := range steps {
		l.Waited(s.waited, s.found)
		if got := l.For(); got != s.want {
			t.Fatalf("step %d: after a wait of %v (found %v) it looks for %v, want %v", i, s.waited, s.found, got, s.want)
		}
	}
}
