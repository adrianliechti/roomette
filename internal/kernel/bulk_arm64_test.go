package kernel

import "testing"

// TestBulkWithoutZeroBlocks is TestBulk on a processor whose system does
// not let a program clear blocks with DC ZVA.
func TestBulkWithoutZeroBlocks(t *testing.T) {
	defer func(before int) { zeroBlock = before }(zeroBlock)
	zeroBlock = 0
	bulk(t)
}
