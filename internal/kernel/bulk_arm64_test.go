package kernel

import "testing"

// TestBulkWithoutZeroBlocks is TestBulk on a processor whose system does
// not let a program clear blocks with DC ZVA.
func TestBulkWithoutZeroBlocks(t *testing.T) {
	defer func(before int) { zeroBlock = before }(zeroBlock)
	zeroBlock = 0
	bulk(t)
}

// TestBulkOtherWays is TestBulk for the routines that the benchmarks
// compare the one in use with.
func TestBulkOtherWays(t *testing.T) {
	for _, mode := range bulkModes[1:] {
		t.Run(mode.name, func(t *testing.T) {
			defer mode.set()()
			bulk(t)
		})
	}
}

// bulkModes are the routines to time: the one in use first.
var bulkModes = []bulkMode{
	{"", func() func() { return func() {} }},
	{"forward", func() func() {
		copyForward = true
		return func() { copyForward = false }
	}},
	{"backward", func() func() {
		copyBackward = true
		return func() { copyBackward = false }
	}},
	{"stores", func() func() {
		before := zeroBlock
		zeroBlock = 0
		return func() { zeroBlock = before }
	}},
}
