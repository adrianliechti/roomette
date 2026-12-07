//go:build arm64 || amd64

package roomette

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/adrianliechti/roomette/internal/virtio/virtiotest"
)

// A request gets random bytes, of which one that asks for very many gets
// entropyMost, and a chain whose buffers are the same memory over and
// over, more of it than the guest has, gets none: its driver is not one.
func TestEntropyBounds(t *testing.T) {
	const size = 4 << 20
	d := virtiotest.New(t, &entropy{}, size)
	small := d.Add(0, nil, 64)
	large := d.Add(0, nil, 1<<20)
	d.Kick(0)
	used := d.Used(0)
	if len(used) != 2 || used[0].Len != 64 || used[1].Len != entropyMost {
		t.Fatalf("answers %+v, want 64 and %d bytes", used, entropyMost)
	}
	if bytes.Equal(small.In[0], make([]byte, 64)) || bytes.Equal(large.In[0][:64], make([]byte, 64)) {
		t.Error("a buffer is zeros")
	}
	if !bytes.Equal(large.In[0][entropyMost:], make([]byte, 1<<20-entropyMost)) {
		t.Error("more of the buffer is written than the answer says")
	}

	// Eight descriptors of the same mebibyte: twice the guest's memory.
	at, buf := d.Alloc(1 << 20)
	const desc, avail = 4096, 4096 + 16*64
	for i := range 8 {
		e := d.Mem[desc+16*i:]
		binary.LittleEndian.PutUint64(e, at)
		binary.LittleEndian.PutUint32(e[8:], 1<<20)
		flags := uint16(2)
		if i < 7 {
			flags |= 1
		}
		binary.LittleEndian.PutUint16(e[12:], flags)
		binary.LittleEndian.PutUint16(e[14:], uint16(i+1))
	}
	binary.LittleEndian.PutUint16(d.Mem[avail+4+2*2:], 0)
	binary.LittleEndian.PutUint16(d.Mem[avail+2:], 3)
	d.Kick(0)
	if !bytes.Equal(buf, make([]byte, len(buf))) {
		t.Error("a chain of more bytes than the guest's memory was answered")
	}
}
