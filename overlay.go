package roomette

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/bits"
	"os"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/adrianliechti/roomette/internal/hostfile"
	"github.com/adrianliechti/roomette/internal/virtio"
)

// An Overlay is a writable disk over a read-only image: it reads as the
// image until the guest writes, and what the guest writes goes to a file of
// its own, the delta. Several overlays may share one image, each with its
// own delta, so that guests start from the same disk without a copy of it.
//
// The delta is a sparse file: a header, a map with a bit for each block of
// 4 KiB that says whether the delta has the block, and the blocks
// themselves, each where it is on the disk. Only the blocks that the guest
// wrote take space, as the host's file system keeps no other part of the
// file, and a block that the guest writes again is written in place. A
// discard or write-zeroes frees the blocks in the delta and marks them its
// own, so that they read as zeros and not as the image.
//
// The map is in memory while the overlay is in use, 32 KiB for each GiB of
// the disk, and reaches the file when the guest flushes, after the blocks it
// marks: with SyncFull or SyncOrdered, after a power failure each block
// reads as the guest last flushed it or as it wrote it since. What the
// guest wrote since its last flush is lost too if this process is killed
// before the guest stops, when Run flushes the overlay.
type Overlay struct {
	f        *os.File
	image    io.ReaderAt
	file     *os.File // the image, where it is a file
	imageEnd int64
	size     int64
	mapAt    int64 // where the map starts in the delta
	dataAt   int64 // where block 0 is in the delta
	noPunch  atomic.Bool

	// A block's bit is set once the delta has it, and never cleared. A
	// page's bit in dirty says that the page of the map changed since the
	// last flush.
	have  []atomic.Uint64
	dirty []atomic.Uint64
	// copying holds the blocks that are being written for the first time,
	// which take the rest of their bytes from the image: a request for one
	// waits for the request that has it.
	copying blockLocks
	// flushing keeps flushes apart: each writes the map as it was when it
	// started.
	flushing sync.Mutex
}

// OverlayBase is the image under an overlay.
type OverlayBase struct {
	// Image is the image's bytes, which must not change while an overlay
	// uses it.
	Image io.ReaderAt
	// Size is how many bytes Image has. A disk that is larger reads as
	// zeros beyond it.
	Size int64
	// ID names the image's content, such as a digest of it or a version
	// that changes whenever the image does. An overlay opens only over an
	// image with the ID, the size and the samples of its content that it
	// was made with.
	ID string
}

const (
	overlayMagic  = "KWDELTA1"
	overlayBlock  = 4096
	overlayHeader = 4096
	overlayAlign  = 1 << 20 // the blocks start at a MiB in the delta
	overlayIDMax  = 1024
	overlayMax    = 1 << 42 // 4 TiB, with a map of 128 MiB
	// overlaySamples blocks of the image, spread over it, identify it
	// besides its ID and size.
	overlaySamples = 16
	// The header: the magic, the block size, the disk's size, the
	// image's size, where the map and the blocks start, the samples'
	// SHA-256, the ID's length and the ID, and a CRC32C of all before it
	// at the end.
	hdrBlock    = 8
	hdrSize     = 16
	hdrImage    = 24
	hdrMap      = 32
	hdrData     = 40
	hdrSamples  = 48
	hdrIDLength = 80
	hdrID       = 82
	hdrCRC      = overlayHeader - 4
)

// ErrOverlayBase is OpenOverlay's error for a delta that was made over
// another image.
var ErrOverlayBase = errors.New("roomette: the delta belongs to another image")

// NewOverlay makes delta an overlay of size bytes over base: what delta
// held is gone, and the disk reads as the image. size is rounded up to a
// full sector. On Windows NewOverlay marks delta sparse where the file
// system has sparse files.
func NewOverlay(delta *os.File, base OverlayBase, size int64) (*Overlay, error) {
	if size <= 0 || size > overlayMax {
		return nil, fmt.Errorf("roomette: an overlay of %d bytes", size)
	}
	if err := base.check(); err != nil {
		return nil, err
	}
	size = (size + 511) &^ 511
	samples, err := base.samples()
	if err != nil {
		return nil, err
	}
	o := newOverlay(delta, base, size)
	h := make([]byte, overlayHeader)
	copy(h, overlayMagic)
	binary.LittleEndian.PutUint32(h[hdrBlock:], overlayBlock)
	binary.LittleEndian.PutUint64(h[hdrSize:], uint64(size))
	binary.LittleEndian.PutUint64(h[hdrImage:], uint64(base.Size))
	binary.LittleEndian.PutUint64(h[hdrMap:], uint64(o.mapAt))
	binary.LittleEndian.PutUint64(h[hdrData:], uint64(o.dataAt))
	copy(h[hdrSamples:], samples[:])
	binary.LittleEndian.PutUint16(h[hdrIDLength:], uint16(len(base.ID)))
	copy(h[hdrID:], base.ID)
	binary.LittleEndian.PutUint32(h[hdrCRC:], crc32.Checksum(h[:hdrCRC], castagnoli))
	if err := delta.Truncate(0); err != nil {
		return nil, err
	}
	if err := hostfile.GrowSparse(delta, o.dataAt+size); err != nil {
		return nil, err
	}
	if _, err := delta.WriteAt(h, 0); err != nil {
		return nil, err
	}
	return o, nil
}

// OpenOverlay opens delta, an overlay that NewOverlay made, over the image
// it was made over: what the guest wrote to it reads as it was last
// flushed. It returns ErrOverlayBase for another image.
func OpenOverlay(delta *os.File, base OverlayBase) (*Overlay, error) {
	if err := base.check(); err != nil {
		return nil, err
	}
	h := make([]byte, overlayHeader)
	if _, err := delta.ReadAt(h, 0); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("roomette: the delta has no header")
		}
		return nil, err
	}
	if string(h[:8]) != overlayMagic || binary.LittleEndian.Uint32(h[hdrCRC:]) != crc32.Checksum(h[:hdrCRC], castagnoli) {
		return nil, errors.New("roomette: not a delta, or its header is damaged")
	}
	size := int64(binary.LittleEndian.Uint64(h[hdrSize:]))
	if binary.LittleEndian.Uint32(h[hdrBlock:]) != overlayBlock || size <= 0 || size > overlayMax || size%512 != 0 {
		return nil, errors.New("roomette: a delta of another format")
	}
	o := newOverlay(delta, base, size)
	if int64(binary.LittleEndian.Uint64(h[hdrMap:])) != o.mapAt || int64(binary.LittleEndian.Uint64(h[hdrData:])) != o.dataAt {
		return nil, errors.New("roomette: a delta of another format")
	}
	n := int(binary.LittleEndian.Uint16(h[hdrIDLength:]))
	if n > overlayIDMax || int64(binary.LittleEndian.Uint64(h[hdrImage:])) != base.Size || string(h[hdrID:hdrID+n]) != base.ID {
		return nil, ErrOverlayBase
	}
	samples, err := base.samples()
	if err != nil {
		return nil, err
	}
	if string(h[hdrSamples:hdrSamples+32]) != string(samples[:]) {
		return nil, ErrOverlayBase
	}
	m := make([]byte, len(o.have)*8)
	if _, err := delta.ReadAt(m, o.mapAt); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	for i := range o.have {
		o.have[i].Store(binary.LittleEndian.Uint64(m[i*8:]))
	}
	return o, nil
}

func newOverlay(delta *os.File, base OverlayBase, size int64) *Overlay {
	blocks := (size + overlayBlock - 1) / overlayBlock
	words := (blocks + 63) / 64
	pages := (words*8 + overlayBlock - 1) / overlayBlock
	o := &Overlay{f: delta, image: base.Image, imageEnd: base.Size, size: size, mapAt: overlayHeader,
		have: make([]atomic.Uint64, words), dirty: make([]atomic.Uint64, (pages+63)/64)}
	o.file, _ = base.Image.(*os.File)
	o.dataAt = (o.mapAt + pages*overlayBlock + overlayAlign - 1) &^ (overlayAlign - 1)
	o.copying.cond.L = &o.copying.mu
	return o
}

func (b OverlayBase) check() error {
	switch {
	case b.Size < 0:
		return fmt.Errorf("roomette: an image of %d bytes", b.Size)
	case b.Size > 0 && b.Image == nil:
		return errors.New("roomette: an overlay without its image")
	case len(b.ID) > overlayIDMax:
		return fmt.Errorf("roomette: an image ID of %d bytes, more than %d", len(b.ID), overlayIDMax)
	}
	return nil
}

// samples is the SHA-256 of the image's size and of overlaySamples of its
// blocks, the first, the last and others evenly between them.
func (b OverlayBase) samples() ([32]byte, error) {
	h := sha256.New()
	binary.Write(h, binary.LittleEndian, b.Size)
	blocks := (b.Size + overlayBlock - 1) / overlayBlock
	n := min(blocks, overlaySamples)
	buf := make([]byte, overlayBlock)
	for i := range n {
		off := overlayBlock * (i * (blocks - 1) / max(n-1, 1))
		p := buf[:min(overlayBlock, b.Size-off)]
		if err := hostfile.ReadAll(b.Image, [][]byte{p}, off); err != nil {
			return [32]byte{}, fmt.Errorf("roomette: read the image: %w", err)
		}
		h.Write(p)
	}
	return [32]byte(h.Sum(nil)), nil
}

// Size is the disk's size in bytes.
func (o *Overlay) Size() int64 { return o.size }

// ReadAt reads the disk.
func (o *Overlay) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("roomette: read before the start of the disk")
	}
	if off >= o.size {
		return 0, io.EOF
	}
	n := min(int64(len(p)), o.size-off)
	if err := o.readv([][]byte{p[:n]}, off); err != nil {
		return 0, err
	}
	if n < int64(len(p)) {
		return int(n), io.EOF
	}
	return int(n), nil
}

// WriteAt writes the disk. What it writes reaches the delta's map with the
// next Sync, or the guest's next flush.
func (o *Overlay) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off > o.size || int64(len(p)) > o.size-off {
		return 0, errors.New("roomette: write beyond the disk")
	}
	if err := o.writev([][]byte{p}, off); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Sync has what was written reach the drive with the map that finds it,
// as a guest's flush does with SyncFull.
func (o *Overlay) Sync() error { return o.flush(SyncFull) }

// has says whether the delta has block b.
func (o *Overlay) has(b int64) bool { return o.have[b/64].Load()&(1<<(b%64)) != 0 }

// all says whether the delta has every block from first to last.
func (o *Overlay) all(first, last int64) bool {
	for b := first; b <= last; b++ {
		if !o.has(b) {
			return false
		}
	}
	return true
}

// mark records that the delta has the blocks from first to last, once
// they are there.
func (o *Overlay) mark(first, last int64) {
	for b := first; b <= last; {
		w := b / 64
		n := min(64-b%64, last-b+1)
		bits := (^uint64(0) >> (64 - n)) << (b % 64)
		if o.have[w].Or(bits)&bits != bits {
			// The page's bit is set after the block's: a flush that takes
			// the page's bit finds the block's.
			page := w * 8 / overlayBlock
			o.dirty[page/64].Or(1 << (page % 64))
		}
		b += n
	}
}

// end is where block b ends: the last block may be shorter.
func (o *Overlay) end(b int64) int64 { return min((b+1)*overlayBlock, o.size) }

// readv reads bufs from the disk at off: each run of blocks from the delta
// or from the image.
func (o *Overlay) readv(bufs [][]byte, off int64) error {
	n := int64(sizeOf(bufs))
	if n == 0 {
		return nil
	}
	end := off + n
	for at := off; at < end; {
		b := at / overlayBlock
		in := o.has(b)
		stop := o.end(b)
		for stop < end && o.has(stop/overlayBlock) == in {
			stop = o.end(stop / overlayBlock)
		}
		stop = min(stop, end)
		part := bufs
		if at > off || stop < end {
			part = span(bufs, at-off, stop-at)
		}
		var err error
		if in {
			err = hostfile.Readv(o.f, part, o.dataAt+at)
		} else {
			err = o.readImage(part, at)
		}
		if err != nil {
			return err
		}
		at = stop
	}
	return nil
}

// readImage reads bufs from the image at off, and zeros beyond its end.
func (o *Overlay) readImage(bufs [][]byte, off int64) error {
	n := int64(sizeOf(bufs))
	inside := max(0, min(n, o.imageEnd-off))
	if inside < n {
		for _, b := range span(bufs, inside, n-inside) {
			clear(b)
		}
		if inside == 0 {
			return nil
		}
		bufs = span(bufs, 0, inside)
	}
	if o.file != nil {
		return hostfile.Readv(o.file, bufs, off)
	}
	return hostfile.ReadAll(o.image, bufs, off)
}

// writev writes bufs to the disk at off. A block that the delta does not
// have yet and that the write does not fill takes the rest of its bytes
// from the image, and the block is written whole.
func (o *Overlay) writev(bufs [][]byte, off int64) error {
	n := int64(sizeOf(bufs))
	if n == 0 {
		return nil
	}
	end := off + n
	first, last := off/overlayBlock, (end-1)/overlayBlock
	if o.all(first, last) {
		return hostfile.Writev(o.f, bufs, o.dataAt+off)
	}
	o.copying.lock(first, last)
	defer o.copying.unlock(first, last)
	// Under the lock no other request marks these blocks: what has says
	// now holds until the write ends.
	head, err := o.whole(first, bufs, off, end)
	if err != nil {
		return err
	}
	var tail []byte
	if last != first {
		if tail, err = o.whole(last, bufs, off, end); err != nil {
			return err
		}
	}
	at, from, to := off, off, end
	var out [][]byte
	if head != nil {
		at, from = first*overlayBlock, o.end(first)
		out = append(out, head)
	}
	if tail != nil {
		to = last * overlayBlock
	}
	if to > from {
		out = append(out, span(bufs, from-off, to-from)...)
	}
	if tail != nil {
		out = append(out, tail)
	}
	if err := hostfile.Writev(o.f, out, o.dataAt+at); err != nil {
		return err
	}
	o.mark(first, last)
	return nil
}

// whole is block b as a write of bufs from off to end leaves it, where the
// write does not fill it and the delta does not have it yet: the image's
// bytes with the write's over them. It is nil for any other block.
func (o *Overlay) whole(b int64, bufs [][]byte, off, end int64) ([]byte, error) {
	start, stop := b*overlayBlock, o.end(b)
	if o.has(b) || off <= start && end >= stop {
		return nil, nil
	}
	block := make([]byte, stop-start)
	if err := o.readImage([][]byte{block}, start); err != nil {
		return nil, err
	}
	from, to := max(off, start), min(end, stop)
	virtio.Read(block[from-start:to-start], span(bufs, from-off, to-from))
	return block, nil
}

// zero has the disk read as zeros from off for n bytes: the delta frees
// the blocks in the range and marks them its own. A discard does only
// that, where the host's file system frees part of a file, and leaves the
// rest as it was: the guest forgets what a discarded range holds. A
// write-zeroes writes zeros where it cannot free, and in the parts of
// blocks at either end.
func (o *Overlay) zero(off, n int64, discard bool) error {
	end := off + n
	from := (off + overlayBlock - 1) / overlayBlock * overlayBlock
	to := end / overlayBlock * overlayBlock
	if end == o.size {
		to = end
	}
	if to <= from {
		from, to = off, off
	}
	if !discard {
		for _, r := range [][2]int64{{off, from}, {to, end}} {
			for at := r[0]; at < r[1]; {
				k := min(r[1]-at, int64(len(hostfile.Zeros)))
				if err := o.writev([][]byte{hostfile.Zeros[:k]}, at); err != nil {
					return err
				}
				at += k
			}
		}
	}
	if to <= from {
		return nil
	}
	first, last := from/overlayBlock, (to-1)/overlayBlock
	o.copying.lock(first, last)
	defer o.copying.unlock(first, last)
	if err := o.punch(o.dataAt+from, to-from); err != nil {
		if discard {
			return nil
		}
		if err := hostfile.WriteZeros(o.f, o.dataAt+from, to-from); err != nil {
			return err
		}
	}
	o.mark(first, last)
	return nil
}

// punch frees the range of the delta, which then reads as zeros, or says
// why not.
func (o *Overlay) punch(off, n int64) error {
	if o.noPunch.Load() {
		return hostfile.ErrNoPunch
	}
	err := hostfile.Punch(o.f, off, n)
	if errors.Is(err, hostfile.ErrNoPunch) {
		o.noPunch.Store(true)
	}
	return err
}

// flush has what was written reach the drive as mode says, and then the
// pages of the map that changed since the last flush, as they were when
// this one started. With SyncNone the pages are written to the file
// without waiting for either.
func (o *Overlay) flush(mode SyncMode) error {
	o.flushing.Lock()
	defer o.flushing.Unlock()
	var pages []int64
	for i := range o.dirty {
		for w := o.dirty[i].Swap(0); w != 0; w &= w - 1 {
			pages = append(pages, int64(i)*64+int64(bits.TrailingZeros64(w)))
		}
	}
	// The pages as they are now: what they mark was written before.
	words := int64(len(o.have))
	m := make([]byte, len(pages)*overlayBlock)
	for i, p := range pages {
		for w := p * overlayBlock / 8; w < min((p+1)*overlayBlock/8, words); w++ {
			binary.LittleEndian.PutUint64(m[int64(i)*overlayBlock+(w*8)%overlayBlock:], o.have[w].Load())
		}
	}
	err := syncDelta(o.f, mode)
	if err == nil && len(pages) > 0 {
		// Pages next to each other in one write.
		for i := 0; i < len(pages) && err == nil; {
			j := i + 1
			for j < len(pages) && pages[j] == pages[j-1]+1 {
				j++
			}
			_, err = o.f.WriteAt(m[i*overlayBlock:j*overlayBlock], o.mapAt+pages[i]*overlayBlock)
			i = j
		}
		if err == nil {
			err = syncDelta(o.f, mode)
		}
	}
	if err != nil {
		for _, p := range pages {
			o.dirty[p/64].Or(1 << (p % 64))
		}
	}
	return err
}

// syncDelta is a flush of the delta's file. Tests see the file as a power
// failure would leave it.
var syncDelta = syncFile

// blockLocks keeps requests for the same blocks apart.
type blockLocks struct {
	mu   sync.Mutex
	cond sync.Cond
	// +checklocks:mu
	held [][2]int64
}

// lock waits until no other request holds a block from first to last,
// and holds them.
func (l *blockLocks) lock(first, last int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for slices.ContainsFunc(l.held, func(r [2]int64) bool { return r[0] <= last && first <= r[1] }) {
		l.cond.Wait()
	}
	l.held = append(l.held, [2]int64{first, last})
}

func (l *blockLocks) unlock(first, last int64) {
	l.mu.Lock()
	i := slices.Index(l.held, [2]int64{first, last})
	l.held = slices.Delete(l.held, i, i+1)
	l.mu.Unlock()
	l.cond.Broadcast()
}

// span is the bytes of bufs from at for n bytes, in slices of them.
func span(bufs [][]byte, at, n int64) [][]byte {
	var out [][]byte
	for _, b := range bufs {
		if n == 0 {
			break
		}
		if at >= int64(len(b)) {
			at -= int64(len(b))
			continue
		}
		k := min(int64(len(b))-at, n)
		out = append(out, b[at:at+k])
		at, n = 0, n-k
	}
	return out
}

func sizeOf(bufs [][]byte) int { return virtio.Size(bufs) }
