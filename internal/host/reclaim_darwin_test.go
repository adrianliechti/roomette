//go:build arm64 || amd64

package host

import (
	"bytes"
	"os"
	"testing"
)

func TestReclaimGuestMapping(t *testing.T) {
	page := os.Getpagesize()
	mem, err := Reserve(uint64(4 * page))
	if err != nil {
		t.Fatal(err)
	}
	defer Release(mem)
	if err := Commit(mem); err != nil {
		t.Fatal(err)
	}
	dirty := bytes.Repeat([]byte{0xa5}, page)
	for i := 0; i < len(mem); i += page {
		copy(mem[i:], dirty)
	}

	Reclaim(mem[page-1 : 3*page+1])
	if !bytes.Equal(mem[page:3*page], make([]byte, 2*page)) {
		t.Error("reclaimed pages still map the old backing memory")
	}
	if !bytes.Equal(mem[:page], dirty) || !bytes.Equal(mem[3*page:], dirty) {
		t.Error("partial pages outside the reclaimed range changed")
	}
	mem[page] = 1
	if mem[page] != 1 {
		t.Error("guest cannot use the reclaimed page again")
	}
}
