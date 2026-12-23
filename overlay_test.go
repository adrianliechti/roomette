package roomette

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/adrianliechti/roomette/internal/hostfile"
)

// testImage is an image of n bytes that are not zero, and its ID.
func testImage(t testing.TB, n int, seed uint64) (*os.File, OverlayBase) {
	t.Helper()
	data := make([]byte, n)
	r := rand.New(rand.NewPCG(seed, 1))
	for i := range data {
		data[i] = byte(r.Uint32()) | 1
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "image"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	return f, OverlayBase{Image: f, Size: int64(n), ID: fmt.Sprintf("test image %d", seed)}
}

func tempFile(t testing.TB) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "delta")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// contents is all of a disk.
func contents(t testing.TB, r io.ReaderAt, size int64) []byte {
	t.Helper()
	b := make([]byte, size)
	if n, err := r.ReadAt(b, 0); int64(n) != size || err != nil && err != io.EOF {
		t.Fatalf("read %d of %d bytes: %v", n, size, err)
	}
	return b
}

// An overlay reads as its image, and as zeros past the image's end, in
// reads of any size and in several buffers.
func TestOverlayReadsImage(t *testing.T) {
	const n, size = 1<<20 + 1000, 2 << 20
	image, base := testImage(t, n, 1)
	o, err := NewOverlay(tempFile(t), base, size)
	if err != nil {
		t.Fatal(err)
	}
	want := append(contents(t, image, n), make([]byte, size-n)...)
	if got := contents(t, o, size); !bytes.Equal(got, want) {
		t.Fatal("the overlay does not read as its image")
	}
	bufs := [][]byte{make([]byte, 1000), make([]byte, 3000), make([]byte, 8192)}
	if err := o.readv(bufs, n-5000); err != nil {
		t.Fatal(err)
	}
	if got := bytes.Join(bufs, nil); !bytes.Equal(got, want[n-5000:n-5000+len(got)]) {
		t.Fatal("a read in several buffers across the image's end")
	}
	// An image that is not a file reads the same.
	o, err = NewOverlay(tempFile(t), OverlayBase{Image: bytes.NewReader(want[:n]), Size: n, ID: base.ID}, size)
	if err != nil {
		t.Fatal(err)
	}
	if got := contents(t, o, size); !bytes.Equal(got, want) {
		t.Fatal("an overlay over a reader does not read as its image")
	}
}

// overlayModel is an overlay beside a plain file that has the same
// operations: the two read the same.
type overlayModel struct {
	t     *testing.T
	o     *Overlay
	delta *os.File
	base  OverlayBase
	plain *os.File
	size  int64
	rand  *rand.Rand
}

func newOverlayModel(t *testing.T, imageSize int, size int64, seed uint64) *overlayModel {
	image, base := testImage(t, imageSize, seed)
	delta := tempFile(t)
	o, err := NewOverlay(delta, base, size)
	if err != nil {
		t.Fatal(err)
	}
	plain := tempFile(t)
	if _, err := plain.Write(contents(t, image, int64(imageSize))); err != nil {
		t.Fatal(err)
	}
	if err := plain.Truncate(size); err != nil {
		t.Fatal(err)
	}
	return &overlayModel{t: t, o: o, delta: delta, base: base, plain: plain, size: size, rand: rand.New(rand.NewPCG(seed, 2))}
}

// span is a random range of the disk: often of whole sectors, as a guest
// writes, sometimes of any bytes, and mostly short.
func (m *overlayModel) span() (int64, int64) {
	var off, n int64
	switch m.rand.IntN(4) {
	case 0:
		n = 1 + m.rand.Int64N(3*overlayBlock)
		off = m.rand.Int64N(m.size - n + 1)
	case 1:
		n = 512 * (1 + m.rand.Int64N(256))
		off = 512 * m.rand.Int64N((m.size-n)/512+1)
	default:
		n = 512 * (1 + m.rand.Int64N(24))
		off = 512 * m.rand.Int64N((m.size-n)/512+1)
	}
	return off, n
}

func (m *overlayModel) write() {
	off, n := m.span()
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(m.rand.Uint32())
	}
	// In up to three buffers.
	cut1 := m.rand.Int64N(n + 1)
	cut2 := cut1 + m.rand.Int64N(n-cut1+1)
	if err := m.o.writev([][]byte{p[:cut1], p[cut1:cut2], p[cut2:]}, off); err != nil {
		m.t.Fatal(err)
	}
	if _, err := m.plain.WriteAt(p, off); err != nil {
		m.t.Fatal(err)
	}
}

// zero is a discard or a write-zeroes. A discard leaves the parts of
// blocks at its ends, and all of its range where the delta's file system
// frees nothing, as they were.
func (m *overlayModel) zero() {
	off, n := m.span()
	discard := m.rand.IntN(2) == 0
	if err := m.o.zero(off, n, discard); err != nil {
		m.t.Fatal(err)
	}
	if discard {
		from := (off + overlayBlock - 1) / overlayBlock * overlayBlock
		to := (off + n) / overlayBlock * overlayBlock
		if off+n == m.size {
			to = m.size
		}
		if to <= from || m.o.noPunch.Load() {
			return
		}
		off, n = from, to-from
	}
	if _, err := m.plain.WriteAt(make([]byte, n), off); err != nil {
		m.t.Fatal(err)
	}
}

func (m *overlayModel) check(o *Overlay) {
	m.t.Helper()
	off, n := m.span()
	got, want := make([]byte, n), make([]byte, n)
	if err := o.readv([][]byte{got}, off); err != nil {
		m.t.Fatal(err)
	}
	if _, err := m.plain.ReadAt(want, off); err != nil {
		m.t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		m.t.Fatalf("%d bytes at %d differ from the plain file", n, off)
	}
}

func (m *overlayModel) checkAll(o *Overlay) {
	m.t.Helper()
	if !bytes.Equal(contents(m.t, o, m.size), contents(m.t, m.plain, m.size)) {
		m.t.Fatal("the disk differs from the plain file")
	}
}

// reopen is the overlay as OpenOverlay finds it in its file.
func (m *overlayModel) reopen() *Overlay {
	m.t.Helper()
	o, err := OpenOverlay(m.delta, m.base)
	if err != nil {
		m.t.Fatal(err)
	}
	return o
}

// Random writes, discards and write-zeroes leave an overlay reading as a
// plain file that had the same, and so does the overlay opened again after
// a Sync. The disk is larger than the image and its last block is short.
func TestOverlayAsPlainFile(t *testing.T) {
	for seed := range uint64(4) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			m := newOverlayModel(t, 300<<10+700, 1<<20+1536, seed)
			for i := range 3000 {
				switch r := m.rand.IntN(100); {
				case r < 60:
					m.write()
				case r < 75:
					m.zero()
				case r < 98:
					m.check(m.o)
				case r < 99:
					if err := m.o.Sync(); err != nil {
						t.Fatal(err)
					}
					m.checkAll(m.reopen())
				default:
					if err := m.o.flush(SyncNone); err != nil {
						t.Fatal(err)
					}
					m.o = m.reopen()
				}
				if i%500 == 0 {
					m.checkAll(m.o)
				}
			}
			m.checkAll(m.o)
		})
	}
}

// Writes of several goroutines to the sectors of the same blocks, which
// the delta does not have yet, all land, as do those of whole blocks.
func TestOverlayConcurrentWrites(t *testing.T) {
	const size, writers = 256 << 10, 8
	_, base := testImage(t, size, 7)
	o, err := NewOverlay(tempFile(t), base, size)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := range writers {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(g), 3))
			// Sector s is writer s%writers's, in a random order, and so
			// is every eighth block, written whole.
			for _, i := range r.Perm(size / 512 / writers) {
				s := int64(i*writers + g)
				if (s*512/overlayBlock)%writers == 0 {
					continue
				}
				if err := o.writev([][]byte{bytes.Repeat([]byte{byte(g + 1)}, 512)}, s*512); err != nil {
					t.Error(err)
					return
				}
			}
			for k := int64(g); k*writers < size/overlayBlock; k += writers {
				if err := o.writev([][]byte{bytes.Repeat([]byte{byte(0x80 + g)}, overlayBlock)}, k*writers*overlayBlock); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	got := contents(t, o, size)
	for s := range int64(size / 512) {
		b := s * 512 / overlayBlock
		want := byte(s%writers + 1)
		if b%writers == 0 {
			want = byte(0x80 + (b/writers)%writers)
		}
		if bytes.Count(got[s*512:s*512+512], []byte{want}) != 512 {
			t.Fatalf("sector %d has %x, not %x", s, got[s*512], want)
		}
	}
}

// After a power failure, a disk reads as the guest last flushed it or as
// it wrote it later, block by block, however much of what was not flushed
// reached the drive. The worst is that the map reached it and the blocks
// that it marks did not: what the file had when it was last flushed, with
// the map as it is. A flush of the file may come at any time, and so may
// the failure: between operations, and as the file is flushed.
func TestOverlayPowerFailure(t *testing.T) {
	for _, mode := range []SyncMode{SyncFull, SyncOrdered} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			m := newOverlayModel(t, 200<<10, 512<<10, uint64(mode)+11)
			blocks := (m.size + overlayBlock - 1) / overlayBlock
			// Each block's contents since the last flush, the first of
			// them flushed.
			since := make([][][32]byte, blocks)
			block := func(d []byte, b int) [32]byte {
				return sha256.Sum256(d[b*overlayBlock : min((b+1)*overlayBlock, len(d))])
			}
			record := func(flushed bool) {
				d := contents(t, m.plain, m.size)
				for b := range since {
					if flushed {
						since[b] = since[b][:0]
					}
					if h := block(d, b); len(since[b]) == 0 || since[b][len(since[b])-1] != h {
						since[b] = append(since[b], h)
					}
				}
			}
			var synced []byte
			crash := func(f *os.File, when string) {
				t.Helper()
				st, err := f.Stat()
				if err != nil {
					t.Fatal(err)
				}
				now := contents(t, f, st.Size())
				if synced == nil {
					return // not even the header has reached the drive
				}
				image := append(bytes.Clone(synced), make([]byte, max(0, len(now)-len(synced)))...)
				copy(image[m.o.mapAt:m.o.dataAt], now[m.o.mapAt:m.o.dataAt])
				failed := tempFile(t)
				if _, err := failed.Write(image); err != nil {
					t.Fatal(err)
				}
				o, err := OpenOverlay(failed, m.base)
				if err != nil {
					t.Fatalf("%s: %v", when, err)
				}
				d := contents(t, o, m.size)
				for b := range since {
					h := block(d, b)
					found := false
					for _, v := range since[b] {
						found = found || v == h
					}
					if !found {
						t.Fatalf("%s: block %d reads as it never was", when, b)
					}
				}
			}
			sync := syncDelta
			t.Cleanup(func() { syncDelta = sync })
			syncDelta = func(f *os.File, mode SyncMode) error {
				crash(f, "as the file is flushed")
				st, err := f.Stat()
				if err != nil {
					return err
				}
				synced = contents(t, f, st.Size())
				return sync(f, mode)
			}
			record(true)
			for i := range 1500 {
				switch r := m.rand.IntN(100); {
				case r < 70:
					m.write()
				case r < 85:
					m.zero()
				case r < 92:
					if err := m.o.flush(mode); err != nil {
						t.Fatal(err)
					}
					record(true)
					continue
				}
				record(false)
				if i%25 == 0 {
					crash(m.delta, fmt.Sprintf("after operation %d", i))
				}
			}
		})
	}
}

// What a guest wrote and did not flush is in the delta's file, but not
// in its map, until the overlay is flushed: if the process ends first, the
// disk reads as it was flushed last.
func TestOverlayProcessEnds(t *testing.T) {
	m := newOverlayModel(t, 64<<10, 64<<10, 5)
	before := contents(t, m.o, m.size)
	m.write()
	if got := contents(t, m.reopen(), m.size); !bytes.Equal(got, before) {
		t.Fatal("what was not flushed reads as written")
	}
	if err := m.o.flush(SyncNone); err != nil {
		t.Fatal(err)
	}
	m.checkAll(m.reopen())
}

// A delta opens only over the image that it was made over, and the
// header of one is checked.
func TestOverlayHeader(t *testing.T) {
	image, base := testImage(t, 1<<20, 3)
	delta := tempFile(t)
	if _, err := delta.Write(bytes.Repeat([]byte{0xff}, 3<<20)); err != nil {
		t.Fatal(err)
	}
	o, err := NewOverlay(delta, base, 1<<20+1)
	if err != nil {
		t.Fatal(err)
	}
	if o.Size() != 1<<20+512 {
		t.Fatalf("an overlay of %d bytes", o.Size())
	}
	if got := contents(t, o, o.Size()); !bytes.Equal(got[:1<<20], contents(t, image, 1<<20)) || !bytes.Equal(got[1<<20:], make([]byte, 512)) {
		t.Fatal("NewOverlay kept some of what the file had")
	}
	if _, err := o.WriteAt([]byte("changed"), 100); err != nil {
		t.Fatal(err)
	}
	if err := o.Sync(); err != nil {
		t.Fatal(err)
	}
	if o, err := OpenOverlay(delta, base); err != nil || o.Size() != 1<<20+512 {
		t.Fatalf("opened again: %v", err)
	}
	// Another ID, another size, or other bytes in a block that it samples.
	other := base
	other.ID += "!"
	if _, err := OpenOverlay(delta, other); !errors.Is(err, ErrOverlayBase) {
		t.Errorf("another ID: %v", err)
	}
	other = base
	other.Size--
	if _, err := OpenOverlay(delta, other); !errors.Is(err, ErrOverlayBase) {
		t.Errorf("another size: %v", err)
	}
	changed := contents(t, image, base.Size)
	changed[base.Size-1]++
	other = base
	other.Image = bytes.NewReader(changed)
	if _, err := OpenOverlay(delta, other); !errors.Is(err, ErrOverlayBase) {
		t.Errorf("another last byte: %v", err)
	}
	// A damaged header, and a file that is no delta.
	if _, err := delta.WriteAt([]byte{1}, hdrSize); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenOverlay(delta, base); err == nil || errors.Is(err, ErrOverlayBase) {
		t.Errorf("a damaged header: %v", err)
	}
	if _, err := OpenOverlay(tempFile(t), base); err == nil {
		t.Error("an empty file opened")
	}
	if _, err := NewOverlay(tempFile(t), OverlayBase{Image: image, Size: 1, ID: string(make([]byte, overlayIDMax+1))}, 4096); err == nil {
		t.Error("an ID that does not fit")
	}
}

// The delta takes space only for the blocks that were written, and gives
// it back when they are discarded.
func TestOverlaySparse(t *testing.T) {
	_, base := testImage(t, 4<<20, 9)
	delta := tempFile(t)
	o, err := NewOverlay(delta, base, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.writev([][]byte{bytes.Repeat([]byte{1}, 1<<20)}, 8<<20); err != nil {
		t.Fatal(err)
	}
	if err := o.flush(SyncNone); err != nil {
		t.Fatal(err)
	}
	used, ok := allocated(delta)
	if !ok {
		t.Skip("no allocated size on this host")
	}
	if used < 1<<20 || used > 2<<20 {
		t.Fatalf("a delta with 1 MiB written takes %d bytes", used)
	}
	if err := o.zero(8<<20, 1<<20, true); err != nil {
		t.Fatal(err)
	}
	if used, _ := allocated(delta); !o.noPunch.Load() && used > 256<<10 {
		t.Fatalf("a delta with 1 MiB discarded takes %d bytes", used)
	}
}

// The overlay beside a plain file: reads of the image and of what was
// written, first writes, which put blocks in the delta, of whole blocks
// and of sectors, and writes again. The plain file reads the image itself,
// and is written where it is sparse, or where it has blocks already.
func BenchmarkOverlay(b *testing.B) {
	const size = 64 << 20
	image, base := testImage(b, size, 13)
	for _, bench := range []struct {
		name    string
		n       int64
		written bool // the delta has every block, the plain file too
		write   bool
	}{
		{"ReadImage/4K", 4 << 10, false, false},
		{"ReadImage/256K", 256 << 10, false, false},
		{"ReadWritten/4K", 4 << 10, true, false},
		{"ReadWritten/256K", 256 << 10, true, false},
		{"FirstWrite/512", 512, false, true},
		{"FirstWrite/4K", 4 << 10, false, true},
		{"FirstWrite/256K", 256 << 10, false, true},
		{"WriteAgain/512", 512, true, true},
		{"WriteAgain/4K", 4 << 10, true, true},
		{"WriteAgain/256K", 256 << 10, true, true},
	} {
		for _, plain := range []bool{false, true} {
			name := "Overlay/" + bench.name
			if plain {
				name = "Plain/" + bench.name
			}
			b.Run(name, func(b *testing.B) {
				var o *Overlay
				var f *os.File
				reset := func() {
					f = tempFile(b)
					switch {
					case plain && !bench.write && !bench.written:
						f = image
					case plain:
						if err := f.Truncate(size); err != nil {
							b.Fatal(err)
						}
						if bench.written {
							if err := hostfile.WriteZeros(f, 0, size); err != nil {
								b.Fatal(err)
							}
						}
					default:
						var err error
						if o, err = NewOverlay(f, base, size); err != nil {
							b.Fatal(err)
						}
						if bench.written {
							for at := int64(0); at < size; at += int64(len(hostfile.Zeros)) {
								if err := o.writev([][]byte{hostfile.Zeros[:]}, at); err != nil {
									b.Fatal(err)
								}
							}
						}
					}
				}
				reset()
				// Each place once, in a random order, a block apart at
				// least.
				step := max(bench.n, overlayBlock)
				places := rand.New(rand.NewPCG(1, 2)).Perm(int(size / step))
				p := make([]byte, bench.n)
				b.SetBytes(bench.n)
				for i := 0; b.Loop(); i++ {
					if i > 0 && i%len(places) == 0 && bench.write && !bench.written {
						b.StopTimer()
						reset()
						b.StartTimer()
					}
					at := int64(places[i%len(places)]) * step
					var err error
					switch {
					case plain && bench.write:
						err = hostfile.Writev(f, [][]byte{p}, at)
					case plain:
						err = hostfile.Readv(f, [][]byte{p}, at)
					case bench.write:
						err = o.writev([][]byte{p}, at)
					default:
						err = o.readv([][]byte{p}, at)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
