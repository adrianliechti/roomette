// Package zdisk keeps a disk image compressed on the host and gives a guest
// its bytes: an Image is an io.ReaderAt that decompresses the part of the
// image that a read asks for, so the guest's kernel needs no compression of
// its own for a read-only root image.
//
//	image, err := zdisk.Open(file, size)
//	disk := roomette.Disk{Image: image, Size: image.Size(), ReadOnly: true}
//
// The compressed form is a Zstandard stream in the seekable format: the
// image in frames, of 256 KiB unless Compress is told otherwise, each of
// which decompresses on its own, and after them a table of the frames'
// sizes in a frame that decompressors skip. Compress writes it, and any zstd decompresses the whole of it
// (zstd -d). The Zstandard is Roomette's own, a small one.
//
// https://github.com/facebook/zstd/blob/dev/contrib/seekable_format/zstd_seekable_compression_format.md
package zdisk

import (
	"container/list"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sort"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// DefaultFrame is how much of the image Compress puts in a frame unless it
// is told otherwise.
const DefaultFrame = 256 << 10

const (
	// cacheSize is how much of the image an Image keeps decompressed, the
	// frames it read last. The guest's page cache keeps what it has read, so
	// this is for reads that are near each other, not for reads that repeat.
	cacheSize = 16 << 20

	skippableMagic = 0x184D2A5E
	seekableMagic  = 0x8F92EAB1
	headerSize     = 8 // of a skippable frame: its magic number and its size
	footerSize     = 9 // of the table: the number of frames, a descriptor, its magic number
	// The format's limits.
	maxFrames    = 0x8000000
	maxFrameSize = 1 << 30
)

// ErrFormat is Open's error for bytes that are not a compressed image: a
// file that is an image as it is, for one.
var ErrFormat = errors.New("zdisk: not a seekable Zstandard stream")

// Compress reads an image from r to its end and writes its compressed form
// to w, in frames that hold frame bytes of the image each, or DefaultFrame
// if frame is 0. A read of one byte decompresses the frame that has it, so
// larger frames make reads that are far apart slower; they also make the
// compressed image smaller. The same image and frame give the same bytes.
func Compress(w io.Writer, r io.Reader, frame int) error {
	if frame == 0 {
		frame = DefaultFrame
	}
	if frame < 0 || frame > maxFrameSize {
		return fmt.Errorf("zdisk: frames of %d bytes", frame)
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithEncoderCRC(true))
	if err != nil {
		return err
	}
	defer enc.Close()

	// The frames are compressed side by side and written in their order.
	type packed struct {
		data []byte
		raw  int
	}
	frames := make(chan chan packed, runtime.GOMAXPROCS(0))
	var failed error
	go func() {
		defer close(frames)
		for {
			raw := make([]byte, frame)
			n, err := io.ReadFull(r, raw)
			if n > 0 {
				done := make(chan packed, 1)
				go func() { done <- packed{enc.EncodeAll(raw[:n], nil), n} }()
				frames <- done
			}
			if err != nil {
				if err != io.EOF && err != io.ErrUnexpectedEOF {
					failed = err
				}
				return
			}
		}
	}()
	var table []byte
	for done := range frames {
		f := <-done
		if err != nil {
			continue // the reader still ends
		}
		if _, err = w.Write(f.data); err != nil {
			continue
		}
		table = binary.LittleEndian.AppendUint32(table, uint32(len(f.data)))
		table = binary.LittleEndian.AppendUint32(table, uint32(f.raw))
	}
	if err != nil {
		return err
	}
	if failed != nil {
		return failed
	}
	count := len(table) / 8
	if count > maxFrames {
		return fmt.Errorf("zdisk: an image of more than %d frames", maxFrames)
	}
	head := binary.LittleEndian.AppendUint32(nil, skippableMagic)
	head = binary.LittleEndian.AppendUint32(head, uint32(len(table)+footerSize))
	table = binary.LittleEndian.AppendUint32(table, uint32(count))
	table = append(table, 0) // no checksums here: each frame ends with its own
	table = binary.LittleEndian.AppendUint32(table, seekableMagic)
	_, err = w.Write(append(head, table...))
	return err
}

// decoder is the one decoder of every Image: it decompresses a frame at a
// time, for as many reads side by side as the host has processors.
var decoder = sync.OnceValue(func() *zstd.Decoder {
	d, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(0), zstd.WithDecoderMaxMemory(maxFrameSize))
	if err != nil {
		panic(err)
	}
	return d
})

// Image is a compressed image's bytes. Reads may run side by side.
type Image struct {
	r io.ReaderAt
	// Where each frame starts in the compressed stream and in the image,
	// and after the last frame where it ends.
	packed, plain []int64

	mu     sync.Mutex
	frames map[int]*frame
	recent *list.List // of *frame, the one read last first
	held   int64      // bytes of the image in frames
	buffer sync.Pool  // of *[]byte, for a frame's compressed bytes
}

// frame is one frame decompressed, or on its way.
type frame struct {
	index int
	ready chan struct{} // closed when data or err is there
	data  []byte
	err   error
	at    *list.Element
}

// Open returns the image whose compressed form is the size bytes of r, as
// Compress or another writer of the seekable format wrote them.
func Open(r io.ReaderAt, size int64) (*Image, error) {
	var foot [footerSize]byte
	if size < headerSize+footerSize {
		return nil, ErrFormat
	}
	if err := readAt(r, foot[:], size-footerSize); err != nil {
		return nil, fmt.Errorf("zdisk: %w", err)
	}
	count, descriptor := int64(binary.LittleEndian.Uint32(foot[:])), foot[4]
	if binary.LittleEndian.Uint32(foot[5:]) != seekableMagic || descriptor&0x7c != 0 || count > maxFrames {
		return nil, ErrFormat
	}
	entry := int64(8)
	if descriptor&0x80 != 0 {
		entry = 12 // with a checksum of the frame's bytes, which the frame has too
	}
	start := size - headerSize - count*entry - footerSize
	if start < 0 {
		return nil, ErrFormat
	}
	table := make([]byte, headerSize+count*entry)
	if err := readAt(r, table, start); err != nil {
		return nil, fmt.Errorf("zdisk: %w", err)
	}
	if binary.LittleEndian.Uint32(table) != skippableMagic ||
		int64(binary.LittleEndian.Uint32(table[4:])) != count*entry+footerSize {
		return nil, ErrFormat
	}
	m := &Image{r: r, packed: make([]int64, count+1), plain: make([]int64, count+1),
		frames: map[int]*frame{}, recent: list.New()}
	for i := range count {
		e := table[headerSize+i*entry:]
		packed, plain := binary.LittleEndian.Uint32(e), binary.LittleEndian.Uint32(e[4:])
		if plain > maxFrameSize {
			return nil, ErrFormat
		}
		m.packed[i+1] = m.packed[i] + int64(packed)
		m.plain[i+1] = m.plain[i] + int64(plain)
	}
	if m.packed[count] != start {
		return nil, ErrFormat
	}
	return m, nil
}

// readAt fills p from r at off. A read that ends where r ends may come with
// io.EOF, as io.ReaderAt allows, and is a whole read nonetheless.
func readAt(r io.ReaderAt, p []byte, off int64) error {
	if n, err := r.ReadAt(p, off); n < len(p) {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return err
	}
	return nil
}

// Size is the image's size in bytes.
func (m *Image) Size() int64 { return m.plain[len(m.plain)-1] }

// ReadAt reads the image's bytes from off on, as io.ReaderAt has it.
func (m *Image) ReadAt(p []byte, off int64) (n int, err error) {
	if off < 0 {
		return 0, errors.New("zdisk: read before the image")
	}
	for size := m.Size(); len(p) > 0 && off < size; {
		// The frame that has the byte at off: frames may be of any size,
		// and of none.
		i := sort.Search(len(m.plain)-2, func(i int) bool { return m.plain[i+1] > off })
		data, err := m.frame(i)
		if err != nil {
			return n, err
		}
		c := copy(p, data[off-m.plain[i]:])
		n, p, off = n+c, p[c:], off+int64(c)
	}
	if len(p) > 0 {
		return n, io.EOF
	}
	return n, nil
}

// frame returns frame i's bytes, decompressed once for the reads that ask
// for it while it is among the recent ones.
func (m *Image) frame(i int) ([]byte, error) {
	m.mu.Lock()
	f := m.frames[i]
	if f != nil {
		m.recent.MoveToFront(f.at)
		m.mu.Unlock()
		<-f.ready
		return f.data, f.err
	}
	f = &frame{index: i, ready: make(chan struct{})}
	f.at = m.recent.PushFront(f)
	m.frames[i] = f
	m.held += m.plain[i+1] - m.plain[i]
	for m.held > cacheSize && m.recent.Len() > 1 {
		m.forget(m.recent.Back().Value.(*frame))
	}
	m.mu.Unlock()

	f.data, f.err = m.decompress(i)
	close(f.ready)
	if f.err != nil {
		// A later read tries again.
		m.mu.Lock()
		if m.frames[i] == f {
			m.forget(f)
		}
		m.mu.Unlock()
	}
	return f.data, f.err
}

// forget takes a frame out of the recent ones. The reads that have it keep it.
func (m *Image) forget(f *frame) {
	m.recent.Remove(f.at)
	delete(m.frames, f.index)
	m.held -= m.plain[f.index+1] - m.plain[f.index]
}

func (m *Image) decompress(i int) ([]byte, error) {
	size, want := int(m.packed[i+1]-m.packed[i]), int(m.plain[i+1]-m.plain[i])
	b, _ := m.buffer.Get().(*[]byte)
	if b == nil {
		b = new([]byte)
	}
	defer m.buffer.Put(b)
	if cap(*b) < size {
		*b = make([]byte, size)
	}
	packed := (*b)[:size]
	if err := readAt(m.r, packed, m.packed[i]); err != nil {
		return nil, fmt.Errorf("zdisk: frame %d: %w", i, err)
	}
	data, err := decoder().DecodeAll(packed, make([]byte, 0, want))
	if err != nil {
		return nil, fmt.Errorf("zdisk: frame %d: %w", i, err)
	}
	if len(data) != want {
		return nil, fmt.Errorf("zdisk: frame %d has %d bytes, not the %d of its table", i, len(data), want)
	}
	return data, nil
}
