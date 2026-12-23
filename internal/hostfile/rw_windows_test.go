package hostfile

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// A file that os opens does its I/O synchronously, so that requests go to
// it with ReadFile and WriteFile at their offsets, not through ReadAt.
func TestSynchronousHandle(t *testing.T) {
	f := tempFile(t, nil)
	c, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var sync bool
	c.Control(func(fd uintptr) { sync = synchronous(windows.Handle(fd)) })
	if !sync {
		t.Fatal("a file that os opened does not do its I/O synchronously")
	}
}

func tempFile(t *testing.T, data []byte) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "disk"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if _, err := f.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	return f
}

// A sparse file gives back a discarded range, which reads as Zeros.
func TestPunchHoleSparse(t *testing.T) {
	const size = 4 << 20
	f := tempFile(t, bytes.Repeat([]byte{1}, size))
	if err := Punch(f, 1<<20, 1<<20); err != ErrNoPunch {
		t.Fatalf("a file that is not sparse: %v", err)
	}
	c, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	markSparse(f)
	var info windows.ByHandleFileInformation
	var sparse error
	c.Control(func(fd uintptr) { sparse = windows.GetFileInformationByHandle(windows.Handle(fd), &info) })
	if sparse != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_SPARSE_FILE == 0 {
		t.Skipf("the file system keeps no sparse files: %v", sparse)
	}
	if err := Punch(f, 1<<20, 1<<20); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, size)
	if _, err := f.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	want := bytes.Repeat([]byte{1}, size)
	clear(want[1<<20 : 2<<20])
	if !bytes.Equal(got, want) {
		t.Fatal("the discarded range does not read as Zeros, or more was cleared")
	}
}
