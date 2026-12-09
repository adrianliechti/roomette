package roomette

import (
	"hash/crc32"

	"github.com/adrianliechti/roomette/internal/kernel"
)

// The kernel computes CRC32C, which ext4 and its journal take of every block
// of metadata they write, from tables, eight bytes at a time. The host's
// processor has instructions for it, so Run answers the kernel's crc32c for
// buffers of crcHostBytes and more.
const (
	crcExport    = "crc32c"
	crcHostBytes = 128 // below this a call to the host costs more than the loop
)

// crcType says whether t is the type of crc32c(crc, data, len).
func crcType(t kernel.FuncType) bool {
	return len(t.Params) == 3 && t.Params[0] == kernel.I32 && t.Params[1] == kernel.I64 && t.Params[2] == kernel.I64 &&
		len(t.Results) == 1 && t.Results[0] == kernel.I32
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// crc32c is the kernel's crc32c(): the CRC without the inversions before and
// after that hash/crc32 applies.
func crc32c(crc uint32, data []byte) uint32 {
	return ^crc32.Update(^crc, castagnoli, data)
}
