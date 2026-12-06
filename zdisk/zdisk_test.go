package zdisk

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// sample is an image of n bytes that compresses, but not to nothing.
func sample(n int) []byte {
	r := rand.New(rand.NewPCG(1, 2))
	data := make([]byte, n)
	for i := 0; i < n; {
		run := 1 + r.IntN(4096)
		b := byte(r.IntN(256))
		for ; run > 0 && i < n; run, i = run-1, i+1 {
			data[i] = b + byte(run&3)
		}
	}
	return data
}

func compress(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := Compress(&out, bytes.NewReader(data), 0); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func open(t *testing.T, packed []byte) *Image {
	t.Helper()
	m, err := Open(bytes.NewReader(packed), int64(len(packed)))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRoundTrip(t *testing.T) {
	for _, size := range []int{0, 1, DefaultFrame - 1, DefaultFrame, DefaultFrame + 1, 5*DefaultFrame + 12345} {
		data := sample(size)
		packed := compress(t, data)
		if again := compress(t, data); !bytes.Equal(packed, again) {
			t.Errorf("%d bytes: compressed twice, two results", size)
		}
		m := open(t, packed)
		if m.Size() != int64(size) {
			t.Fatalf("%d bytes: size %d", size, m.Size())
		}
		got := make([]byte, size)
		if n, err := m.ReadAt(got, 0); n != size || err != nil || !bytes.Equal(got, data) {
			t.Errorf("%d bytes: read %d, %v", size, n, err)
		}
		// Past the end, as an io.ReaderAt answers.
		if n, err := m.ReadAt(make([]byte, 10), int64(size)-3); size >= 3 && (n != 3 || err != io.EOF) {
			t.Errorf("%d bytes: a read over the end: %d, %v", size, n, err)
		}
		if n, err := m.ReadAt(make([]byte, 1), int64(size)); n != 0 || err != io.EOF {
			t.Errorf("%d bytes: a read at the end: %d, %v", size, n, err)
		}
		if _, err := m.ReadAt(make([]byte, 1), -1); err == nil {
			t.Errorf("%d bytes: a read before the image succeeded", size)
		}
	}
}

// eager is a reader that says io.EOF with the read that reaches its end, as
// an io.ReaderAt may.
type eager struct{ b []byte }

func (e eager) ReadAt(p []byte, off int64) (int, error) {
	n := copy(p, e.b[off:])
	if off+int64(n) == int64(len(e.b)) {
		return n, io.EOF
	}
	return n, nil
}

func TestReaderThatEndsWithEOF(t *testing.T) {
	data := sample(DefaultFrame + 100)
	packed := compress(t, data)
	m, err := Open(eager{packed}, int64(len(packed)))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(data))
	if n, err := m.ReadAt(got, 0); n != len(data) || err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read %d, %v", n, err)
	}
}

// Frames of other sizes than the default: smaller, larger, and larger than
// the image.
func TestFrameSizes(t *testing.T) {
	data := sample(3<<20 + 5)
	sizes := map[int]int{}
	for _, frame := range []int{4096, 1 << 20, 8 << 20} {
		var out bytes.Buffer
		if err := Compress(&out, bytes.NewReader(data), frame); err != nil {
			t.Fatal(err)
		}
		m := open(t, out.Bytes())
		got := make([]byte, len(data))
		if n, err := m.ReadAt(got, 0); n != len(data) || err != nil || !bytes.Equal(got, data) {
			t.Errorf("frames of %d: read %d, %v", frame, n, err)
		}
		if want := (len(data) + frame - 1) / frame; len(m.plain)-1 != want {
			t.Errorf("frames of %d: %d frames, not %d", frame, len(m.plain)-1, want)
		}
		sizes[frame] = out.Len()
	}
	if sizes[4096] <= sizes[1<<20] {
		t.Errorf("small frames gave the smaller image: %v", sizes)
	}
	if err := Compress(io.Discard, bytes.NewReader(data), -1); err == nil {
		t.Error("frames of -1 bytes")
	}
}

// Reads from many goroutines, more of the image than the frames it keeps.
func TestReadsSideBySide(t *testing.T) {
	data := sample(3*cacheSize + 777)
	m := open(t, compress(t, data))
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(g), 9))
			buf := make([]byte, 3*DefaultFrame)
			for range 300 {
				off, n := r.IntN(len(data)), 1+r.IntN(len(buf)-1)
				n = min(n, len(data)-off)
				if got, err := m.ReadAt(buf[:n], int64(off)); got != n || err != nil || !bytes.Equal(buf[:n], data[off:off+n]) {
					t.Errorf("read of %d at %d: %d, %v", n, off, got, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.held > cacheSize || len(m.frames) != m.recent.Len() {
		t.Errorf("keeps %d bytes in %d frames (%d listed), of at most %d", m.held, len(m.frames), m.recent.Len(), cacheSize)
	}
}

// A stream from another writer of the format: frames of several sizes, one
// of them empty, and a table with checksums.
func TestOtherWriter(t *testing.T) {
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	data := sample(100_000)
	var packed, table []byte
	rest := data
	for _, n := range []int{1, 0, 70_000, 29_999} {
		f := enc.EncodeAll(rest[:n], nil)
		packed = append(packed, f...)
		table = binary.LittleEndian.AppendUint32(table, uint32(len(f)))
		table = binary.LittleEndian.AppendUint32(table, uint32(n))
		table = binary.LittleEndian.AppendUint32(table, 0xdeadbeef) // not read
		rest = rest[n:]
	}
	packed = binary.LittleEndian.AppendUint32(packed, skippableMagic)
	packed = binary.LittleEndian.AppendUint32(packed, uint32(len(table)+footerSize))
	packed = append(packed, table...)
	packed = binary.LittleEndian.AppendUint32(packed, 4)
	packed = append(packed, 0x80)
	packed = binary.LittleEndian.AppendUint32(packed, seekableMagic)

	m := open(t, packed)
	got := make([]byte, len(data))
	if n, err := m.ReadAt(got, 0); n != len(data) || err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read %d, %v", n, err)
	}
	if n, err := m.ReadAt(got[:5], 69_999); n != 5 || err != nil || !bytes.Equal(got[:5], data[69_999:70_004]) {
		t.Fatalf("read over two frames: %d, %v", n, err)
	}
}

func TestNotAnImage(t *testing.T) {
	packed := compress(t, sample(3*DefaultFrame))
	damaged := func(change func(b []byte) []byte) []byte { return change(bytes.Clone(packed)) }
	for name, b := range map[string][]byte{
		"empty":           nil,
		"short":           packed[len(packed)-10:],
		"no table":        packed[:len(packed)-footerSize],
		"cut at the head": packed[100:],
		"plain zstd":      plain(t),
		"reserved bits":   damaged(func(b []byte) []byte { b[len(b)-5] = 4; return b }),
		"too many frames": damaged(func(b []byte) []byte { binary.LittleEndian.PutUint32(b[len(b)-9:], 4); return b }),
	} {
		if _, err := Open(bytes.NewReader(b), int64(len(b))); !errors.Is(err, ErrFormat) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Damage in a frame is the error of the reads that need the frame.
	b := damaged(func(b []byte) []byte { b[len(b)/2] ^= 0xff; return b })
	m := open(t, b)
	if _, err := m.ReadAt(make([]byte, m.Size()), 0); err == nil {
		t.Error("read a damaged frame")
	}
	if n, err := m.ReadAt(make([]byte, 100), 0); n != 100 || err != nil {
		t.Errorf("the frame before the damage: %d, %v", n, err)
	}
}

// plain is a Zstandard stream without the table of its frames.
func plain(t *testing.T) []byte {
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	return enc.EncodeAll(sample(1000), nil)
}

// What Compress writes is a Zstandard stream to the zstd command too.
func TestZstdCommand(t *testing.T) {
	zstdPath, err := exec.LookPath("zstd")
	if err != nil {
		t.Skip("no zstd command")
	}
	data := sample(3*DefaultFrame + 99)
	path := filepath.Join(t.TempDir(), "image.zst")
	if err := os.WriteFile(path, compress(t, data), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(zstdPath, "-dc", path).Output()
	if err != nil || !bytes.Equal(out, data) {
		t.Fatalf("zstd -dc: %d bytes, %v", len(out), err)
	}
}

type failing struct{ err error }

func (f failing) Read([]byte) (int, error)    { return 0, f.err }
func (f failing) Write(p []byte) (int, error) { return 0, f.err }

func TestCompressErrors(t *testing.T) {
	want := errors.New("no")
	if err := Compress(io.Discard, io.MultiReader(bytes.NewReader(sample(2*DefaultFrame)), failing{want}), 0); err != want {
		t.Errorf("a read that fails: %v", err)
	}
	if err := Compress(failing{want}, bytes.NewReader(sample(40*DefaultFrame)), 0); err != want {
		t.Errorf("a write that fails: %v", err)
	}
}

func BenchmarkRead(b *testing.B) {
	data := sample(64 << 20)
	var out bytes.Buffer
	if err := Compress(&out, bytes.NewReader(data), 0); err != nil {
		b.Fatal(err)
	}
	m, err := Open(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 128<<10)
	b.SetBytes(int64(len(buf)))
	for i := 0; b.Loop(); i++ {
		if _, err := m.ReadAt(buf, int64(i)*int64(len(buf))%int64(len(data)-len(buf))); err != nil {
			b.Fatal(err)
		}
	}
}
