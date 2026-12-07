package a64

import "testing"

// withoutLSE has the translator use the host's exclusives where it would
// use its compare and swap, and returns what puts that back.
func withoutLSE() func() {
	was := exclusiveLSE
	exclusiveLSE = false
	return func() { exclusiveLSE = was }
}

// The software reservation can survive another CPU changing the value and
// putting it back. The host access that checks the value again must acquire
// from that CPU's release before the guest enters its critical section.
func TestSharedStoreExclusiveAcquires(t *testing.T) {
	was := exclusiveLSE
	t.Cleanup(func() { exclusiveLSE = was })
	for _, tc := range []struct {
		name string
		lse  bool
		mask uint32
		want uint32
	}{
		{"LSE CASAB", true, 0xffe0fc00, 0x08e07c00},
		{"exclusive LDAXRB", false, 0xfffffc00, 0x085ffc00},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exclusiveLSE = tc.lse
			tr := translator{e: &Engine{shared: true}}
			if !tr.atomic(0x08057c24) { // stxrb w5, w4, [x1]
				t.Fatal("STXRB was not translated")
			}
			for _, word := range tr.w {
				if word&tc.mask == tc.want {
					return
				}
			}
			t.Errorf("STXRB was translated without an acquire: %08x", tr.w)
		})
	}
}
