//go:build amd64 || arm64

package roomette

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/hostfile"
	"github.com/adrianliechti/roomette/internal/virtio"
	"github.com/adrianliechti/roomette/internal/virtio/virtiotest"
)

// A blkTest is a disk with a driver for it.
type blkTest struct {
	t    *testing.T
	disk *disk
	*virtiotest.Driver
}

func newBlkTest(t *testing.T, d Disk) *blkTest {
	t.Helper()
	disks, err := prepareDisks([]Disk{d}, 1)
	if err != nil {
		t.Fatal(err)
	}
	return &blkTest{t: t, disk: disks[0], Driver: virtiotest.New(t, disks[0], 1<<20)}
}

// send makes a request of the disk: its header, what it writes, and room
// for what it reads and for its status. It says whether the request ended
// at once.
func (b *blkTest) send(op uint32, sector uint64, out []byte, in ...int) (*virtiotest.Request, bool) {
	b.t.Helper()
	header := make([]byte, blkHeaderSize)
	binary.LittleEndian.PutUint32(header, op)
	binary.LittleEndian.PutUint64(header[8:], sector)
	bufs := [][]byte{header}
	if out != nil {
		bufs = append(bufs, out)
	}
	r := b.Add(0, bufs, append(in, 1)...)
	b.Kick(0)
	for _, u := range b.Used(0) {
		if u.Head == r.Head {
			return r, true
		}
		b.t.Fatalf("the disk returned request %d", u.Head)
	}
	return r, false
}

// do is send for a request that ends at once, with its status.
func (b *blkTest) do(op uint32, sector uint64, out []byte, in ...int) (*virtiotest.Request, uint8) {
	b.t.Helper()
	r, ended := b.send(op, sector, out, in...)
	if !ended {
		b.t.Fatalf("operation %d did not end where it was sent", op)
	}
	return r, r.In[len(r.In)-1][0]
}

// await is the requests that the disk's worker finished: n of them.
func (b *blkTest) await(n int) []uint16 {
	b.t.Helper()
	var heads []uint16
	for len(heads) < n {
		select {
		case <-b.Woken:
		case <-time.After(10 * time.Second):
			b.t.Fatalf("the worker finished %d of %d requests", len(heads), n)
		}
		if !b.Poll() {
			continue
		}
		for _, u := range b.Used(0) {
			heads = append(heads, u.Head)
		}
	}
	return heads
}

// ranges is what a discard or a write-zeroes sends: one range of sectors.
func ranges(off, n uint64) []byte {
	b := make([]byte, blkRangeSize)
	binary.LittleEndian.PutUint64(b, off/512)
	binary.LittleEndian.PutUint32(b[8:], uint32(n/512))
	return b
}

func TestDiskFinalSector(t *testing.T) {
	data := bytes.Repeat([]byte{0xaa}, 513)
	file, err := os.CreateTemp(t.TempDir(), "disk")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	image := newBlkTest(t, Disk{Image: bytes.NewReader(data), Size: 513})
	writable := newBlkTest(t, Disk{File: file, Size: 513, Sync: SyncNone})
	features := uint64(blkSegMax | blkMultiQueue | blkFlushes | blkWritesZeroes)
	if hostfile.CanPunch {
		features |= blkDiscards
	}
	for i, b := range []*blkTest{image, writable} {
		want := []uint64{blkSegMax | blkMultiQueue | blkReadOnly, features}[i]
		if got := b.disk.Features(); got != want {
			t.Errorf("disk %d offers %#x, want %#x", i, got, want)
		}
		config := b.Config(0, blkConfigSize)
		if sectors := binary.LittleEndian.Uint64(config); sectors != 2 {
			t.Errorf("disk %d has %d sectors", i, sectors)
		}
		if n := binary.LittleEndian.Uint16(config[blkConfigQueues:]); n != 1 {
			t.Errorf("disk %d has %d queues", i, n)
		}
	}
	// The last sector, of which the image has one byte.
	r, status := image.do(blkIn, 1, nil, 512)
	if sector := r.In[0]; status != blkOK || sector[0] != 0xaa || !bytes.Equal(sector[1:], make([]byte, 511)) {
		t.Fatalf("last sector read returned %d, data starts %x", status, sector[:8])
	}
	sector := append([]byte{0xaa}, make([]byte, 511)...)
	if _, status := image.do(blkOut, 1, sector); status != blkIOError {
		t.Fatalf("read-only write returned %d", status)
	}
	if _, status := writable.do(blkOut, 1, sector); status != blkOK || !writable.disk.unsynced.Load() {
		t.Fatalf("write returned %d", status)
	}
	if _, status := writable.do(blkFlush, 0, nil); status != blkOK || writable.disk.unsynced.Load() {
		t.Fatalf("flush returned %d", status)
	}
	stored := make([]byte, 512)
	if _, err := file.ReadAt(stored, 512); err != nil || !bytes.Equal(stored, sector) {
		t.Fatalf("last sector on disk: %v", err)
	}
	if _, status := writable.do(blkOut, 2, sector); status != blkIOError || writable.disk.unsynced.Load() {
		t.Fatalf("out-of-range write returned %d", status)
	}
	r, status = writable.do(blkGetID, 0, nil, blkIDSize)
	if id := string(bytes.TrimRight(r.In[0], "\x00")); status != blkOK || id != "roomette-0" {
		t.Fatalf("the disk's serial number is %q (%d)", id, status)
	}
}

func TestDiskRequestBounds(t *testing.T) {
	for _, size := range []int64{-1, math.MaxInt64} {
		if _, err := prepareDisks([]Disk{{Size: size}}, 1); err == nil {
			t.Fatalf("accepted disk size %d", size)
		}
	}
	b := newBlkTest(t, Disk{Image: bytes.NewReader(make([]byte, 4096)), Size: 4096})
	// A chain that is no request comes back with nothing written.
	for _, out := range [][]byte{make([]byte, blkHeaderSize-1), make([]byte, blkHeaderSize)} {
		in := []int{1}
		if len(out) == blkHeaderSize {
			in = nil // no room for the status
		}
		r := b.Add(0, [][]byte{out}, in...)
		b.Kick(0)
		if used := b.Used(0); len(used) != 1 || used[0].Head != r.Head || used[0].Len != 0 {
			t.Fatalf("a chain with %d bytes and %d buffers to write came back as %v", len(out), len(in), used)
		}
	}
	if _, status := b.do(blkIn, 0, nil, 100); status != blkIOError {
		t.Fatalf("a read of part of a sector returned %d", status)
	}
	if _, status := b.do(blkIn, 8, nil, 512); status != blkIOError {
		t.Fatalf("a read past the end returned %d", status)
	}
	if _, status := b.do(blkIn, math.MaxUint64/256, nil, 512); status != blkIOError {
		t.Fatalf("a read at a sector that overflows returned %d", status)
	}
	if _, status := b.do(9, 0, nil); status != blkUnsupported {
		t.Fatalf("an unknown operation returned %d", status)
	}
	// A header that shares its buffer with nothing reads the same as one
	// that comes in two.
	header := make([]byte, blkHeaderSize)
	r := b.Add(0, [][]byte{header[:5], header[5:]}, 512, 1)
	b.Kick(0)
	if used := b.Used(0); len(used) != 1 || used[0].Len != 513 || r.In[1][0] != blkOK {
		t.Fatalf("a read with a header in two buffers: %v, status %d", used, r.In[1][0])
	}
}

func tempDisk(t *testing.T, data []byte) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "disk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if _, err := f.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	return f
}

// gate is an image whose reads wait until it is opened.
type gate struct {
	open chan struct{}
	io.ReaderAt
}

func (g gate) ReadAt(b []byte, off int64) (int, error) {
	<-g.open
	return g.ReaderAt.ReadAt(b, off)
}

// A disk's worker serves the requests that move more than inlineMax while
// the guest goes on; a CPU of the guest returns them when the disk asks for
// one. A smaller request ends where it is sent.
func TestDiskWorker(t *testing.T) {
	const size, n = 1 << 20, 2 * inlineMax
	b := newBlkTest(t, Disk{File: tempDisk(t, make([]byte, size)), Size: size, Sync: SyncNone})
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i * 7)
	}
	write, ended := b.send(blkOut, 8, data)
	if ended {
		t.Fatal("a large write ended where it was sent")
	}
	if heads := b.await(1); heads[0] != write.Head || write.In[0][0] != blkOK {
		t.Fatalf("returned %v, status %d", heads, write.In[0][0])
	}
	// Read back in two buffers.
	read, ended := b.send(blkIn, 8, nil, n/2, n/2)
	if ended {
		t.Fatal("a large read ended where it was sent")
	}
	if heads := b.await(1); heads[0] != read.Head || read.In[2][0] != blkOK {
		t.Fatalf("returned %v, status %d", heads, read.In[2][0])
	}
	if !bytes.Equal(append(bytes.Clone(read.In[0]), read.In[1]...), data) {
		t.Fatal("the read did not return the write")
	}
	if b.disk.inflight.Load() != 0 {
		t.Fatal("the worker still counts a request")
	}
	if _, status := b.do(blkFlush, 0, nil); status != blkOK || b.disk.unsynced.Load() {
		t.Fatalf("the flush did not take: %d", status)
	}
	if r, status := b.do(blkIn, 8, nil, 4096); status != blkOK || !bytes.Equal(r.In[0], data[:4096]) {
		t.Fatalf("a small read returned %d", status)
	}
}

// A small request does not wait for one that a worker has.
func TestDiskInlineBesideWorker(t *testing.T) {
	g := gate{make(chan struct{}), bytes.NewReader(bytes.Repeat([]byte{1}, 1<<20))}
	b := newBlkTest(t, Disk{Image: g, Size: 1 << 20})
	big, ended := b.send(blkIn, 0, nil, 2*inlineMax)
	if ended {
		t.Fatal("a large read ended where it was sent")
	}
	// The gate holds the large read; the small one is served here, past it.
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(g.open)
	}()
	if _, status := b.do(blkIn, 0, nil, 512); status != blkOK {
		t.Fatalf("a small read returned %d", status)
	}
	if heads := b.await(1); heads[0] != big.Head {
		t.Fatalf("returned %v", heads)
	}
}

// A read from a file that ends inside the disk reads zeros past its end,
// across buffers.
func TestDiskReadPastFileEnd(t *testing.T) {
	b := newBlkTest(t, Disk{File: tempDisk(t, bytes.Repeat([]byte{9}, 1000)), Size: 8192})
	header := make([]byte, blkHeaderSize)
	r := b.Add(0, [][]byte{header}, 4096, 2048, 1)
	for _, buf := range r.In[:2] {
		for i := range buf {
			buf[i] = 0xee
		}
	}
	b.Kick(0)
	if used := b.Used(0); len(used) != 1 || used[0].Len != 6145 || r.In[2][0] != blkOK {
		t.Fatalf("read returned %v, status %d", used, r.In[2][0])
	}
	want := append(bytes.Repeat([]byte{9}, 1000), make([]byte, 3096)...)
	if !bytes.Equal(r.In[0], want) || !bytes.Equal(r.In[1], make([]byte, 2048)) {
		t.Fatal("wrong data past the end of the file")
	}
}

// A discard frees what the host's file system can of its range, and
// write-zeroes leaves its range reading as zeros, to the byte.
func TestDiskDiscardAndWriteZeroes(t *testing.T) {
	const size = 4 << 20
	file := tempDisk(t, bytes.Repeat([]byte{0x5a}, size))
	b := newBlkTest(t, Disk{File: file, Size: size, Sync: SyncNone})
	readonly := newBlkTest(t, Disk{Image: bytes.NewReader(nil), Size: size})
	// The worker serves these.
	run := func(b *blkTest, op uint32, off, n uint64) uint8 {
		t.Helper()
		r, ended := b.send(op, 0, ranges(off, n))
		if !ended {
			b.await(1)
		}
		return r.In[0][0]
	}
	stored := func(off, n int64) []byte {
		buf := make([]byte, n)
		if _, err := file.ReadAt(buf, off); err != nil {
			t.Fatal(err)
		}
		return buf
	}
	if status := run(b, blkDiscard, 1<<20, 1<<20); status != blkOK {
		t.Fatalf("discard returned %d", status)
	}
	if punched := !b.disk.noPunch.Load(); b.disk.unsynced.Load() != punched {
		t.Fatalf("a discard that freed space (%t) left the disk to flush (%t)", punched, b.disk.unsynced.Load())
	}
	if got := stored(1<<20, 1<<20); hostfile.CanPunch && !b.disk.noPunch.Load() && !bytes.Equal(got, make([]byte, 1<<20)) {
		t.Fatal("a discard that the file system took left data")
	}
	// Sectors that do not fill the host's blocks, on either side.
	const at, n = 3<<20 + 512, 3*4096 + 1024
	if status := run(b, blkWriteZeroes, at, n); status != blkOK {
		t.Fatalf("write-zeroes returned %d", status)
	}
	if !bytes.Equal(stored(at, n), make([]byte, n)) {
		t.Fatal("write-zeroes left data")
	}
	if !bytes.Equal(stored(at-512, 512), bytes.Repeat([]byte{0x5a}, 512)) || !bytes.Equal(stored(at+n, 512), bytes.Repeat([]byte{0x5a}, 512)) {
		t.Fatal("write-zeroes cleared data beside its range")
	}
	for _, op := range []uint32{blkDiscard, blkWriteZeroes} {
		if status := run(readonly, op, 0, 4096); status != blkIOError {
			t.Fatalf("operation %d on a read-only disk returned %d", op, status)
		}
	}
	if _, status := readonly.do(blkOut, 0, make([]byte, 4096)); status != blkIOError {
		t.Fatalf("a write to a read-only disk returned %d", status)
	}
	if status := run(b, blkDiscard, size-512, 1024); status != blkIOError {
		t.Fatalf("a discard past the end returned %d", status)
	}
	if _, status := b.do(blkDiscard, 0, make([]byte, 2*blkRangeSize)); status != blkIOError {
		t.Fatalf("a discard of two ranges returned %d", status)
	}
}

type limitedConsole struct{ n int }

func (w limitedConsole) Write(b []byte) (int, error) { return min(len(b), w.n), io.ErrClosedPipe }

func TestWASIConsoleWrites(t *testing.T) {
	w := wasi{mem: make(ram, 64), console: limitedConsole{2}}
	w.mem.WriteUint32Le(0, 32)
	w.mem.WriteUint32Le(4, 5)
	w.mem.WriteUint32Le(8, 32)
	w.mem.WriteUint32Le(12, 5)
	args := []uint64{1, 0, 2, 24}
	if status := w.call("fd_write", args); status != 0 || binary.LittleEndian.Uint32(w.mem[24:]) != 2 {
		t.Fatalf("short write: status %d, count %d", status, binary.LittleEndian.Uint32(w.mem[24:]))
	}
	w.console = limitedConsole{}
	if status := w.call("fd_write", args); status != wasiIO {
		t.Fatalf("failed write returned %d", status)
	}
	args[0], args[2] = 99, 0
	if status := w.call("fd_write", args); status != wasiBadFile {
		t.Fatalf("empty write with bad descriptor returned %d", status)
	}
}

func TestPollClockAtAddressZero(t *testing.T) {
	m := machine{mem: make(ram, 136), vio: virtio.NewBus(nil, nil, nil)}
	m.mem.WriteUint64Le(0, 1234)
	m.mem.WriteUint64Le(24, math.MaxUint64)
	m.mem.WriteUint64Le(48, 5678)
	const event, count = 96, 128
	for _, tc := range []struct {
		n    uint64
		want uint64
	}{{2, 5678}, {1, 1234}} {
		if tc.n == 1 {
			m.mem.WriteUint64Le(24, 0)
		}
		if status := m.poll(t.Context(), nil, false, func() {}, 0, event, tc.n, count); status != 0 || binary.LittleEndian.Uint32(m.mem[count:]) != 1 || binary.LittleEndian.Uint64(m.mem[event:]) != tc.want {
			t.Fatalf("%d subscriptions: status %d, event %x", tc.n, status, m.mem[event:count+4])
		}
	}
}

// With several CPUs each sends its own disk requests, on a queue of its
// own: small ones end on the CPU, larger ones where a CPU returns what the
// disk's worker finished. What
// programs write at once in both, they read back at once, and the host's
// file holds it.
func TestGuestDiskOnEveryCPU(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the guest")
	}
	f := tempDisk(t, nil)
	if err := f.Truncate(32 << 20); err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/busybox sh
B=/bin/busybox
$B mount -t devtmpfs dev /dev
$B mount -t proc proc /proc
$B mount -t tmpfs tmp /tmp
$B mount -t sysfs sys /sys
$B dmesg | $B grep 'virtio_blk.*\[vda\]'
echo "queues: $($B ls /sys/block/vda/mq | $B wc -l)"
$B dd if=/dev/urandom of=/tmp/p bs=1M count=8 status=none
# Two programs at once, on both CPUs: one in small requests, one in large.
$B dd if=/tmp/p of=/dev/vda bs=4k oflag=direct status=none &
$B dd if=/tmp/p of=/dev/vda bs=1M seek=8 oflag=direct status=none &
wait
$B sync
$B dd if=/dev/vda of=/tmp/q bs=1M count=8 iflag=direct status=none &
$B dd if=/dev/vda of=/tmp/r bs=4k skip=2048 count=2048 iflag=direct status=none &
wait
$B cmp /tmp/p /tmp/q && $B cmp /tmp/p /tmp/r && echo "the same, read back"
echo "sha256 $($B sha256sum /tmp/p | $B cut -d' ' -f1)"
exec $B poweroff -f
`
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var console bytes.Buffer
	if err := Run(ctx, Config{Kernel: Bundle, CPUs: 2, Memory: 512 << 20, Console: &console, Disks: []Disk{{File: f, Size: 32 << 20}},
		InitFiles: map[string][]byte{"init": []byte(script)}}); err != nil {
		t.Fatalf("%v\n%s", err, console.String())
	}
	out := console.String()
	if !strings.Contains(out, "queues: 2") || !strings.Contains(out, "the same, read back") {
		t.Fatalf("guest output:\n%s", out)
	}
	stored := make([]byte, 16<<20)
	if _, err := f.ReadAt(stored, 0); err != nil {
		t.Fatal(err)
	}
	for _, half := range [][]byte{stored[:8<<20], stored[8<<20:]} {
		if sum := fmt.Sprintf("sha256 %x", sha256.Sum256(half)); !strings.Contains(out, sum) {
			t.Fatalf("the host's file has %s, the guest wrote:\n%s", sum, out)
		}
	}
}

// A guest that ends without warning leaves no zeros in a file on its data
// disk that a program appends to: the file is only as long as what of it had
// reached the disk (/init mounts the disk with buffered_iomap). The guest's
// writeback is put off and the fsync of another file commits the journal
// first, which is the order that lost the data every time.
func TestGuestDataDiskAfterKill(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the guest")
	}
	template, err := DataDiskTemplate(Bundle)
	if err != nil {
		t.Fatal(err)
	}
	f := tempDisk(t, nil)
	if err := Seed(f, template); err != nil {
		t.Fatal(err)
	}
	// boot runs script in the base shell's place, after /init, until the
	// guest ends or the console says KILL.
	boot := func(script string) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		out := &killer{cancel: cancel}
		err := Run(ctx, Config{Kernel: Bundle, Memory: 256 << 20, Console: out, Disks: []Disk{{File: f, Size: 4 << 30}},
			InitFiles: map[string][]byte{"test": []byte("#!/bin/busybox sh\n" + script + "\npoweroff -f\n"),
				"etc/inittab": []byte("::sysinit:/bin/sh -c '/test >/dev/console 2>&1'\n")}})
		return out.String(), err
	}
	out, err := boot(`echo 360000 > /proc/sys/vm/dirty_expire_centisecs
echo 360000 > /proc/sys/vm/dirty_writeback_centisecs
mount -o remount,commit=600 /data
echo first > /data/log
sync
echo second >> /data/log
echo done | dd of=/data/other conv=fsync 2>/dev/null
echo KILL
sleep 100`)
	if !strings.Contains(out, "KILL") {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err = boot(`echo "other: $(cat /data/other)"
echo "log: $(tr '\000' 0 < /data/log | tr '\n' ' ')"`)
	if err != nil || !strings.Contains(out, "other: done") {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "log: first ") || strings.Contains(out, "log: first 0") {
		t.Errorf("the file that was appended to is not what reached the disk (0 for a zero byte):\n%s", out)
	}
}

// killer is a console that calls cancel once it reads KILL.
type killer struct {
	bytes.Buffer
	cancel func()
}

func (k *killer) Write(p []byte) (int, error) {
	n, err := k.Buffer.Write(p)
	if bytes.Contains(k.Bytes(), []byte("KILL")) {
		k.cancel()
	}
	return n, err
}

// Seed makes a file the template's disk whatever the file held, and keeps
// a file that was longer as long.
func TestSeedReplacesFile(t *testing.T) {
	template, err := DataDiskTemplate(Bundle)
	if err != nil {
		t.Fatal(err)
	}
	seed := func(old []byte, size int64) *os.File {
		f := tempDisk(t, old)
		if size > 0 {
			if err := f.Truncate(size); err != nil {
				t.Fatal(err)
			}
		}
		if err := Seed(f, template); err != nil {
			t.Fatal(err)
		}
		return f
	}
	head := func(f *os.File) []byte {
		b := make([]byte, 8<<20)
		if _, err := f.ReadAt(b, 0); err != nil {
			t.Fatal(err)
		}
		return b
	}
	size := func(f *os.File) int64 {
		st, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	empty, junk := seed(nil, 0), seed(bytes.Repeat([]byte{0xa5}, 8<<20), 0)
	if size(empty) != 4<<30 || size(junk) != 4<<30 {
		t.Fatalf("seeded disks of %d and %d bytes", size(empty), size(junk))
	}
	if !bytes.Equal(head(empty), head(junk)) {
		t.Fatal("Seed left some of what the file held")
	}
	if long := seed(nil, 6<<30); size(long) != 6<<30 {
		t.Fatalf("a file of 6 GiB is %d bytes after Seed", size(long))
	}
}
