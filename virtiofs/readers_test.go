package virtiofs

import (
	"fmt"
	"testing"
	"testing/fstest"
)

// A closingFile counts its closes.
type closingFile struct {
	File
	closed *int
}

func (f closingFile) Close() error {
	*f.closed++
	return f.File.Close()
}

// The server keeps the files that it reads for the kernel of a share that
// is only read open, the last maxReaders of them, and closes each when no
// request reads it any more: one that it lets go of while a request reads
// it, the request closes.
func TestReaders(t *testing.T) {
	files := fstest.MapFS{}
	for i := range maxReaders + 2 {
		files[fmt.Sprint("f", i)] = &fstest.MapFile{Data: []byte(fmt.Sprint(i))}
	}
	var closed int
	var d device
	d.init("test", readOnlyFS{closingReads{FromFS(files).(readOnlyFS).reads, &closed}}, Options{})
	if !d.readOnly {
		t.Fatal("a share that is only read is not")
	}
	nodes := make([]*node, maxReaders+2)
	for i := range nodes {
		a, err := d.fs.Stat(fmt.Sprint("f", i))
		if err != nil {
			t.Fatal(err)
		}
		nodes[i] = d.child(d.root, fmt.Sprint("f", i), &a)
	}
	read := func(n *node) *reader {
		t.Helper()
		r, e := d.reader(n)
		if e != 0 {
			t.Fatal(e)
		}
		return r
	}
	// One that a request reads while the others come.
	busy := read(nodes[0])
	for _, n := range nodes[1:maxReaders] {
		d.done(read(n))
	}
	if again := read(nodes[1]); again.gone || closed != 0 {
		t.Errorf("a reader of the last %d: gone %v, %d closed", maxReaders, again.gone, closed)
	} else {
		d.done(again)
	}
	// The next lets go of the one that was read longest ago, which the
	// request that reads it closes.
	d.done(read(nodes[maxReaders]))
	if !busy.gone || closed != 0 {
		t.Fatalf("the oldest reader: gone %v, %d closed while it is read", busy.gone, closed)
	}
	buf := make([]byte, 8)
	if n, _ := busy.file.ReadAt(buf, 0); string(buf[:n]) != "0" {
		t.Errorf("read %q", buf[:n])
	}
	d.done(busy)
	if closed != 1 {
		t.Errorf("%d closed after the request", closed)
	}
	// The kernel forgets a file, and the server closes it.
	d.forget(nodes[2].id, 1)
	if closed != 2 {
		t.Errorf("%d closed after a forget", closed)
	}
	// Another mount closes them all.
	d.clear()
	if closed != maxReaders+1 {
		t.Errorf("%d closed after another mount, not %d", closed, maxReaders+1)
	}
}

// closingReads is the reading half of an FS whose files count their
// closes.
type closingReads struct {
	reads
	closed *int
}

func (c closingReads) Open(name string, flags OpenFlags) (File, error) {
	f, err := c.reads.Open(name, flags)
	if err != nil {
		return nil, err
	}
	return closingFile{f, c.closed}, nil
}
