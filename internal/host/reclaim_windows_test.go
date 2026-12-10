//go:build arm64 || amd64

package host

import (
	"bytes"
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestReclaimTrimsGuestWorkingSet(t *testing.T) {
	page := os.Getpagesize()
	mem, err := Reserve(uint64(4 * page))
	if err != nil {
		t.Fatal(err)
	}
	defer Release(mem)
	if err := Commit(mem); err != nil {
		t.Fatal(err)
	}

	// The guest dirties its two neighbors and one of the reported pages.
	dirty := bytes.Repeat([]byte{0xa5}, page)
	copy(mem, dirty)
	copy(mem[page:], dirty)
	copy(mem[3*page:], dirty)
	Reclaim(mem[page-1 : 3*page+1])

	for _, off := range []int{page, 2 * page} {
		info := windows.PSAPI_WORKING_SET_EX_INFORMATION{VirtualAddress: windows.Pointer(unsafe.Pointer(&mem[off]))}
		if err := windows.QueryWorkingSetEx(windows.CurrentProcess(), uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			t.Fatal(err)
		}
		if info.VirtualAttributes.Valid() {
			t.Errorf("reported page %d is resident after reclaim", off/page)
		}
	}
	if !bytes.Equal(mem[:page], dirty) || !bytes.Equal(mem[3*page:], dirty) {
		t.Fatal("reclaim changed a partial page")
	}

	// Both reported pages can be reused through the original mapping.
	reused := bytes.Repeat([]byte{0x5a}, 2*page)
	copy(mem[page:3*page], reused)
	if !bytes.Equal(mem[page:3*page], reused) {
		t.Fatal("writing the reclaimed pages failed")
	}
}
