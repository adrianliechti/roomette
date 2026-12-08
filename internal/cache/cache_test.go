package cache

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"
)

func open(t testing.TB, root string, max int64) *Dir {
	t.Helper()
	d, err := Open(root, max)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// path is where the entry of kind and key is.
func (d *Dir) entryPath(kind string, key []byte) string {
	name := d.name(kind, key)
	return filepath.Join(d.path, kind, fmt.Sprintf("%x", name))
}

func TestProgram(t *testing.T) {
	if Program() == "" {
		t.Fatal("the test has no build ID")
	}
	if id := buildID(filepath.Join(t.TempDir(), "none")); id != "" {
		t.Errorf("a file that is not there: %q", id)
	}
	self, err := os.ReadFile("cache.go")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "source")
	os.WriteFile(path, self, 0o600)
	if id := buildID(path); id != "" {
		t.Errorf("a file that is no executable: %q", id)
	}
	// The note in an ELF file, after another of the same size and type.
	elf := append([]byte("\x7fELF\x02\x01\x01\x00"), 4, 0, 0, 0, 4, 0, 0, 0, 4, 0, 0, 0, 'G', 'N', 'U', 0, 1, 2, 3, 4)
	elf = append(elf, 4, 0, 0, 0, 5, 0, 0, 0, 4, 0, 0, 0, 'G', 'o', 0, 0, 'a', '/', 'b', '/', 'c')
	if id := elfBuildID(elf); id != "a/b/c" {
		t.Errorf("ELF build ID %q", id)
	}
	if id := elfBuildID(elf[:len(elf)-1]); id != "" {
		t.Errorf("ELF build ID past the end: %q", id)
	}
}

// An entry is there after Store, for its kind and key only, and the files
// are the user's alone.
func TestHitAndMiss(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cache")
	d := open(t, root, 0)
	if b := d.Load("kernel", []byte("k")); b != nil {
		t.Fatalf("an empty cache has %q", b)
	}
	if err := d.Store("kernel", []byte("k"), []byte("hello, "), nil, []byte("world")); err != nil {
		t.Fatal(err)
	}
	if b := d.Load("kernel", []byte("k")); string(b) != "hello, world" {
		t.Fatalf("Load: %q", b)
	}
	for _, c := range []struct{ kind, key string }{{"kernel", "K"}, {"x64", "k"}, {"kernel", ""}} {
		if b := d.Load(c.kind, []byte(c.key)); b != nil {
			t.Errorf("%s %q: %q", c.kind, c.key, b)
		}
	}
	if err := d.Store("kernel", []byte("k"), []byte("again")); err != nil {
		t.Fatal(err)
	}
	if b := d.Load("kernel", []byte("k")); string(b) != "again" {
		t.Fatalf("Load after another Store: %q", b)
	}
	if b, err := os.ReadFile(filepath.Join(root, tagName)); err != nil || string(b) != tag {
		t.Errorf("tag %q: %v", b, err)
	}
	if runtime.GOOS != "windows" {
		for path, want := range map[string]os.FileMode{
			root: 0o700, filepath.Join(root, layout): 0o700, filepath.Join(root, layout, "kernel"): 0o700,
			d.entryPath("kernel", []byte("k")): 0o600,
		} {
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != want {
				t.Errorf("%s: %v, %v", path, info.Mode(), err)
			}
		}
	}
	if n, err := Size(root); err != nil || n != headerSize+5 {
		t.Errorf("Size: %d, %v", n, err)
	}
}

// An entry that is not whole is no entry, and is removed.
func TestCorruptEntries(t *testing.T) {
	d := open(t, t.TempDir(), 0)
	data := bytes.Repeat([]byte("code"), 1000)
	key := []byte("key")
	path := d.entryPath("kernel", key)
	for name, spoil := range map[string]func(b []byte) []byte{
		"a byte of the data":   func(b []byte) []byte { b[headerSize+100] ^= 1; return b },
		"the last byte":        func(b []byte) []byte { b[len(b)-1] ^= 0x80; return b },
		"the checksum":         func(b []byte) []byte { b[8] ^= 1; return b },
		"the length":           func(b []byte) []byte { b[16]--; return b[:len(b)-1] },
		"the magic":            func(b []byte) []byte { b[0] = 'R'; return b },
		"the name":             func(b []byte) []byte { b[headerSize-1] ^= 1; return b },
		"the zeros":            func(b []byte) []byte { b[13] = 1; return b },
		"a short file":         func(b []byte) []byte { return b[:len(b)-10] },
		"a longer file":        func(b []byte) []byte { return append(b, 0) },
		"the header alone":     func(b []byte) []byte { return b[:headerSize] },
		"less than the header": func(b []byte) []byte { return b[:headerSize-1] },
		"nothing":              func(b []byte) []byte { return nil },
		"another entry's file": func([]byte) []byte {
			d.Store("kernel", []byte("other"), data)
			b, _ := os.ReadFile(d.entryPath("kernel", []byte("other")))
			return b
		},
	} {
		if err := d.Store("kernel", key, data); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, spoil(b), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := d.Load("kernel", key); got != nil {
			t.Errorf("%s: %d bytes", name, len(got))
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s: the file is still there (%v)", name, err)
		}
	}
	// A directory where the entry would be is none either.
	os.Mkdir(path, 0o700)
	if got := d.Load("kernel", key); got != nil {
		t.Errorf("a directory: %d bytes", len(got))
	}
}

// An entry that others can write to is no entry.
func TestEntryOthersCanWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has access control lists")
	}
	root := t.TempDir()
	d := open(t, root, 0)
	d.Store("kernel", []byte("k"), []byte("data"))
	path := d.entryPath("kernel", []byte("k"))
	os.Chmod(path, 0o622)
	if b := d.Load("kernel", []byte("k")); b != nil {
		t.Errorf("an entry that others can write to: %q", b)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the entry that others can write to is still there (%v)", err)
	}
	d.Store("kernel", []byte("k"), []byte("data"))
	os.Chmod(path, 0o644)
	if b := d.Load("kernel", []byte("k")); string(b) != "data" {
		t.Errorf("an entry that others can read: %q", b)
	}
	os.Chmod(root, 0o777)
	if _, err := Open(root, 0); err == nil {
		t.Error("Open of a directory that others can write to")
	}
	os.Chmod(root, 0o700)
	file := filepath.Join(root, "file")
	os.WriteFile(file, nil, 0o600)
	if _, err := Open(file, 0); err == nil {
		t.Error("Open of a file")
	}
}

// Another build of the program, or another layout, finds nothing of this
// one's; Prune removes the directories of other layouts, but nothing from a
// directory without the tag.
func TestVersions(t *testing.T) {
	root := t.TempDir()
	d := open(t, root, 0)
	d.Store("kernel", []byte("k"), []byte("data"))
	other := &Dir{root: d.root, path: d.path, max: d.max, program: d.program + "x"}
	if b := other.Load("kernel", []byte("k")); b != nil {
		t.Errorf("another build found %q", b)
	}
	if b := d.Load("kernel", []byte("k")); string(b) != "data" {
		t.Errorf("this build found %q", b)
	}

	old := filepath.Join(root, "v0", "kernel")
	os.MkdirAll(old, 0o700)
	os.WriteFile(filepath.Join(old, "0123"), []byte("old"), 0o600)
	keep := []string{filepath.Join(root, "notes"), filepath.Join(root, "vx", "file"), filepath.Join(root, layout, "kernel", "notes")}
	for _, path := range keep {
		os.MkdirAll(filepath.Dir(path), 0o700)
		os.WriteFile(path, nil, 0o600)
	}

	// Without the tag, nothing goes.
	os.Remove(filepath.Join(root, tagName))
	if err := Prune(root, 0); err != nil {
		t.Fatal(err)
	}
	if err := Clear(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Error("an untagged directory lost the other layout")
	}
	if b := d.Load("kernel", []byte("k")); string(b) != "data" {
		t.Errorf("an untagged directory lost an entry: %q", b)
	}

	d = open(t, root, 0)
	if err := Prune(root, DefaultMax); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "v0")); !os.IsNotExist(err) {
		t.Errorf("the other layout is still there: %v", err)
	}
	if b := d.Load("kernel", []byte("k")); string(b) != "data" {
		t.Errorf("Prune removed an entry: %q", b)
	}
	for _, path := range keep {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("Prune removed %s", path)
		}
	}
	if err := Clear(root); err != nil {
		t.Fatal(err)
	}
	if b := d.Load("kernel", []byte("k")); b != nil {
		t.Errorf("Clear left an entry: %q", b)
	}
	for _, path := range keep[:2] {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("Clear removed %s", path)
		}
	}
	// The directory works on after a Clear.
	if err := d.Store("kernel", []byte("k"), []byte("new")); err != nil {
		t.Fatal(err)
	}
	if b := d.Load("kernel", []byte("k")); string(b) != "new" {
		t.Errorf("after Clear: %q", b)
	}
}

// Prune keeps the entries used last, up to its limit, and Store prunes.
func TestEviction(t *testing.T) {
	root := t.TempDir()
	const size = 1000
	data := make([]byte, size-headerSize)
	d := open(t, root, 0)
	start := time.Now().Add(-time.Hour)
	for i := range 10 {
		key := []byte{byte(i)}
		d.Store("kernel", key, data)
		at := start.Add(time.Duration(i) * time.Minute)
		os.Chtimes(d.entryPath("kernel", key), at, at)
	}
	// The first two are used now.
	d.Load("kernel", []byte{0})
	d.Load("kernel", []byte{1})
	if err := Prune(root, 5*size+size/2); err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		got := d.Load("kernel", []byte{byte(i)}) != nil
		if want := i < 2 || i >= 7; got != want {
			t.Errorf("entry %d: there %t, want %t", i, got, want)
		}
	}
	if n, _ := Size(root); n != 5*size {
		t.Errorf("%d bytes after Prune", n)
	}

	// A Dir of 16 entries' bytes prunes when it opened and stored first,
	// and after it stored one more.
	d = open(t, root, 16*size)
	for i := range 40 {
		key := []byte{byte(100 + i)}
		d.Store("x64", key, data)
		at := start.Add(time.Duration(10+i) * time.Minute)
		os.Chtimes(d.entryPath("x64", key), at, at)
		if n, _ := Size(root); n > 17*size {
			t.Fatalf("%d bytes after %d entries", n, i+1)
		}
	}
	if n, _ := Size(root); n < 16*size {
		t.Errorf("%d bytes left of 16 entries' worth", n)
	}
}

// Partial files go when they are older than a write takes.
func TestPartialFiles(t *testing.T) {
	root := t.TempDir()
	d := open(t, root, 0)
	d.Store("kernel", []byte("k"), []byte("data"))
	dir := filepath.Join(root, layout, "kernel")
	old, young := filepath.Join(dir, partial+"1"), filepath.Join(dir, partial+"2")
	os.WriteFile(old, []byte("old"), 0o600)
	os.WriteFile(young, []byte("young"), 0o600)
	at := time.Now().Add(-2 * partialAge)
	os.Chtimes(old, at, at)
	if err := Prune(root, DefaultMax); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("an old partial file is still there")
	}
	if _, err := os.Stat(young); err != nil {
		t.Error("a young partial file is gone")
	}
	if b := d.Load("kernel", []byte("k")); string(b) != "data" {
		t.Errorf("Prune removed an entry: %q", b)
	}
}

// payload is what writer w stores under key k: every byte says who and
// which, so that a reader sees whether an entry is one writer's whole.
func payload(w, k int) []byte {
	return bytes.Repeat([]byte{byte(w), byte(k)}, 2000+100*w+k)
}

// whole says whether b is one writer's whole payload of key k.
func whole(b []byte, k int) bool {
	return len(b) > 0 && bytes.Equal(b, payload(int(b[0]), k))
}

// exercise stores and loads keys of a directory that others use at the
// same time, with a limit that has it prune all along, and reports an
// entry that is not one writer's whole.
func exercise(root string, w int) error {
	d, err := Open(root, 20<<10)
	if err != nil {
		return err
	}
	for i := range 200 {
		k := i % 7
		if b := d.Load("kernel", []byte{byte(k)}); b != nil && !whole(b, k) {
			return fmt.Errorf("writer %d: key %d has %d bytes that are no writer's", w, k, len(b))
		}
		// On Windows a file that another has open can be neither
		// replaced nor removed: a Store fails then, and the entry stays
		// another writer's whole.
		if err := d.Store("kernel", []byte{byte(k)}, payload(w, k)); err != nil && runtime.GOOS != "windows" {
			return fmt.Errorf("writer %d: %v", w, err)
		}
	}
	return nil
}

// Goroutines and processes that use one directory at once see whole
// entries, and leave no partial files.
func TestConcurrentWriters(t *testing.T) {
	if w := os.Getenv("CACHE_TEST_WRITER"); w != "" {
		n, _ := strconv.Atoi(w)
		if err := exercise(os.Getenv("CACHE_TEST_ROOT"), n); err != nil {
			t.Fatal(err)
		}
		return
	}
	root := t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for w := range 4 {
		wg.Go(func() { errs <- exercise(root, w) })
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for w := 4; w < 8; w++ {
		wg.Go(func() {
			cmd := exec.Command(exe, "-test.run=^TestConcurrentWriters$")
			cmd.Env = append(os.Environ(), "CACHE_TEST_WRITER="+strconv.Itoa(w), "CACHE_TEST_ROOT="+root)
			if out, err := cmd.CombinedOutput(); err != nil {
				errs <- fmt.Errorf("process %d: %v\n%s", w, err, out)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	entries, partials, err := files(root)
	if err != nil || len(partials) != 0 || len(entries) == 0 {
		t.Errorf("%d entries and %d partial files: %v", len(entries), len(partials), err)
	}
	d := open(t, root, 0)
	for k := range 7 {
		if b := d.Load("kernel", []byte{byte(k)}); b != nil && !whole(b, k) {
			t.Errorf("key %d: %d bytes that are no writer's", k, len(b))
		}
	}
}
