//go:build amd64 || arm64

package roomette

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// An overlay is a disk as a file is: its reads, writes, discards,
// write-zeroes and flushes, where they are sent and on the worker. It is
// flushed when it stops, and what the guest wrote is in it after.
func TestDiskOverlay(t *testing.T) {
	const size = 2 << 20
	image, base := testImage(t, size/2, 21)
	delta := tempFile(t)
	o, err := NewOverlay(delta, base, size)
	if err != nil {
		t.Fatal(err)
	}
	b := newBlkTest(t, Disk{Overlay: o, Sync: SyncFull})
	if b.disk.Size != size {
		t.Fatalf("a disk of %d bytes", b.disk.Size)
	}
	orig := contents(t, image, size/2)
	want := append(bytes.Clone(orig), make([]byte, size/2)...)
	if r, status := b.do(blkIn, 0, nil, 4096, 4096); status != blkOK || !bytes.Equal(append(r.In[0], r.In[1]...), want[:8192]) {
		t.Fatalf("a read of the image returned %d", status)
	}
	// A small write that does not fill its blocks, where it is sent, and a
	// large one on the worker across the image's end.
	small := bytes.Repeat([]byte{0xa1}, 1536)
	if _, status := b.do(blkOut, 3, small); status != blkOK {
		t.Fatalf("a small write returned %d", status)
	}
	copy(want[3*512:], small)
	large := bytes.Repeat([]byte{0xb2}, 2*inlineMax)
	at := size/2 - inlineMax + 512
	r, ended := b.send(blkOut, uint64(at/512), large)
	if !ended {
		b.await(1)
	}
	if r.In[0][0] != blkOK {
		t.Fatalf("a large write returned %d", r.In[0][0])
	}
	copy(want[at:], large)
	for _, op := range []struct {
		op      uint32
		off, n  uint64
		discard bool
	}{{blkWriteZeroes, 8192 + 512, 3 * 4096, false}, {blkDiscard, 64 << 10, 128 << 10, true}} {
		r, ended := b.send(op.op, 0, ranges(op.off, op.n))
		if !ended {
			b.await(1)
		}
		if r.In[0][0] != blkOK {
			t.Fatalf("operation %d returned %d", op.op, r.In[0][0])
		}
		if !op.discard || !o.noPunch.Load() {
			clear(want[op.off : op.off+op.n])
		}
	}
	if !b.disk.unsynced.Load() {
		t.Fatal("nothing to flush after writes")
	}
	if _, status := b.do(blkFlush, 0, nil); status != blkOK || b.disk.unsynced.Load() {
		t.Fatalf("a flush returned %d", status)
	}
	if got := contents(t, o, size); !bytes.Equal(got, want) {
		t.Fatal("the overlay does not read as written")
	}
	// Unflushed, then stopped.
	if _, status := b.do(blkOut, 0, []byte(strings.Repeat("x", 512))); status != blkOK {
		t.Fatalf("a write returned %d", status)
	}
	copy(want, strings.Repeat("x", 512))
	b.disk.Stop()
	reopened, err := OpenOverlay(delta, base)
	if err != nil {
		t.Fatal(err)
	}
	if got := contents(t, reopened, size); !bytes.Equal(got, want) {
		t.Fatal("the overlay opened again does not read as written")
	}
	if !bytes.Equal(contents(t, image, size/2), orig) {
		t.Fatal("the image changed")
	}
	// What a disk may not be.
	for _, d := range []Disk{{Overlay: o, Size: size + 512}, {Overlay: o, File: delta}, {Overlay: o, Image: image}} {
		if _, err := prepareDisks([]Disk{d}, 1); err == nil {
			t.Errorf("%+v is a disk", d)
		}
	}
	ro := newBlkTest(t, Disk{Overlay: o, ReadOnly: true})
	if _, status := ro.do(blkOut, 0, make([]byte, 512)); status != blkIOError {
		t.Fatalf("a write to a read-only overlay returned %d", status)
	}
}

// A guest makes an ext4 file system of an overlay its own: two guests in
// turn over one image, which does not change, each starting where the one
// before stopped.
func TestGuestOverlay(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the guest")
	}
	template, err := DataDiskTemplate(Bundle)
	if err != nil {
		t.Fatal(err)
	}
	seeded := tempFile(t)
	if err := Seed(seeded, template); err != nil {
		t.Fatal(err)
	}
	// The guests have the image to read only.
	image, err := os.Open(seeded.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer image.Close()
	st, err := image.Stat()
	if err != nil {
		t.Fatal(err)
	}
	// Its start, which has most of what the template wrote, and when it
	// was last written.
	sum := func() string {
		h := sha256.New()
		if _, err := io.Copy(h, io.NewSectionReader(image, 0, 64<<20)); err != nil {
			t.Fatal(err)
		}
		st, err := image.Stat()
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x %v", h.Sum(nil), st.ModTime())
	}
	before := sum()
	base := OverlayBase{Image: image, Size: st.Size(), ID: "data disk template"}
	delta := tempFile(t)
	if _, err := NewOverlay(delta, base, 8<<30); err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/busybox sh
B=/bin/busybox
$B mount -t devtmpfs dev /dev
$B mount -t proc proc /proc
$B mkdir -p /mnt
$B mount -t ext4 -o discard /dev/vda /mnt || exec $B poweroff -f
$B df -k /mnt | $B tail -1
if [ -f /mnt/first ]; then
	$B sha256sum /mnt/first | $B cut -d' ' -f1
	$B ls /mnt
	$B rm /mnt/first
else
	$B dd if=/dev/urandom of=/mnt/first bs=64k count=64 status=none
	$B dd if=/dev/urandom of=/mnt/gone bs=64k count=64 status=none
	$B sync
	$B rm /mnt/gone
	$B sha256sum /mnt/first | $B cut -d' ' -f1
fi
$B umount /mnt
echo done
exec $B poweroff -f
`
	boot := func() string {
		o, err := OpenOverlay(delta, base)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		var console bytes.Buffer
		if err := Run(ctx, Config{Kernel: Bundle, CPUs: 2, Memory: 512 << 20, Console: &console, Disks: []Disk{{Overlay: o, Sync: SyncOrdered}},
			InitFiles: map[string][]byte{"init": []byte(script)}}); err != nil {
			t.Fatalf("%v\n%s", err, console.String())
		}
		out := console.String()
		if !strings.Contains(out, "done") {
			t.Fatalf("guest output:\n%s", out)
		}
		return out
	}
	first := boot()
	lines := strings.Fields(first)
	hash := lines[len(lines)-2]
	if second := boot(); !strings.Contains(second, hash) || strings.Contains(second, "gone") {
		t.Fatalf("the second guest found:\n%s\nthe first:\n%s", second, first)
	}
	if sum() != before {
		t.Fatal("the image changed")
	}
}
