package a64

import "testing"

func TestFromHWCAP(t *testing.T) {
	for _, test := range []struct {
		name          string
		hwcap, hwcap2 uint64
		want          uint64
	}{
		{"baseline", 3, 0, 0},
		{"Cortex-A72", 0xff, 0, IsaAES | IsaPMULL | IsaSHA1 | IsaSHA2 | IsaCRC32},
		{"all", ^uint64(0), ^uint64(0), SupportedISA},
		{"without a base", 1<<4 | 1<<9 | 1<<21 | 1<<23 | 1<<26 | 1<<30, 1<<0 | 1<<7, 0},
	} {
		if got := FromHWCAP(test.hwcap, test.hwcap2); got != test.want {
			t.Errorf("%s: %#x, want %#x", test.name, got, test.want)
		}
	}
}
