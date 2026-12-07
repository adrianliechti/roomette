package virtiofs

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// The server holds the directories that the guest looks into, and names a
// file to a Dir by the nearest of them: through a rename of the host's, and
// for as long as the guest knows the directory.
func TestHeldDirectories(t *testing.T) {
	if !holdDirs {
		t.Skip("the host's Dir has the server name its files by their paths")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b", "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "b", "c", "f"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, err := NewDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	var d device
	d.init("test", dir, Options{})
	defer d.clear()

	// The nodes of a lookup, with the attributes that the guest has.
	look := func(parent *node, name string) *node {
		t.Helper()
		d.tree.RLock()
		defer d.tree.RUnlock()
		place, e := d.at(parent, name)
		if e != 0 {
			t.Fatalf("at %q: %v", name, e)
		}
		a, err := d.files.statAt(place)
		if err != nil {
			t.Fatalf("stat %q: %v", place.path, err)
		}
		return d.child(parent, name, &a)
	}
	at := func(n *node, name string) at {
		t.Helper()
		d.tree.RLock()
		defer d.tree.RUnlock()
		place, e := d.at(n, name)
		if e != 0 {
			t.Fatalf("at %q: %v", name, e)
		}
		return place
	}
	held := func(n *node) bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return n.held != nil
	}

	a := look(d.root, "a")
	b := look(a, "b")
	if !held(a) || held(b) {
		t.Fatal("a directory that the guest looked into is not held, or one that it did not is")
	}
	c := look(b, "c")
	f := look(c, "f")
	if !held(b) || !held(c) || held(f) {
		t.Fatal("the directories on the way are not held")
	}
	if p := at(f, ""); p.path != "a/b/c/f" || p.dir != c.held || p.name != "f" {
		t.Errorf("the file is %+v, not f in its directory", p)
	}
	if p := at(c, ""); p.path != "a/b/c" || p.dir != c.held || p.name != "." {
		t.Errorf("the directory is %+v, not itself", p)
	}

	// Below a directory that is held, one that is not: the rest of the
	// path goes from the one that is.
	d.mu.Lock()
	d.let(c)
	d.mu.Unlock()
	if p := at(f, ""); p.dir != b.held || p.name != "c/f" {
		t.Errorf("the file is %+v, not c/f in b", p)
	}
	look(c, "f")
	if !held(c) {
		t.Fatal("the directory is not held again")
	}

	// The host renames a directory that the guest knows: the guest's
	// names in it are what they were, the files in the renamed directory.
	if err := os.Rename(filepath.Join(root, "a", "b"), filepath.Join(root, "a", "x")); err != nil {
		t.Fatal(err)
	}
	if a, err := d.files.statAt(at(f, "")); err != nil || a.Size != 4 {
		t.Errorf("the file after the host's rename: %v, %d bytes", err, a.Size)
	}
	if _, err := dir.Stat("a/b/c/f"); err == nil {
		t.Error("the path of before the rename still names the file")
	}

	// A directory that the guest forgets is let go.
	d.forget(f.id, 1)
	d.forget(c.id, 1)
	d.mu.Lock()
	count := d.held
	d.mu.Unlock()
	if count != 2 {
		t.Errorf("%d directories held after the guest forgot one of three", count)
	}

	// No more than maxHeld, and the rest by their paths.
	many := filepath.Join(root, "many")
	for i := range maxHeld + 2 {
		if err := os.MkdirAll(filepath.Join(many, fmt.Sprint(i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m := look(d.root, "many")
	var last *node
	for i := range maxHeld + 2 {
		last = look(m, fmt.Sprint(i))
		at(last, "x")
	}
	d.mu.Lock()
	count = d.held
	d.mu.Unlock()
	if count != maxHeld || held(last) {
		t.Errorf("%d directories held, of at most %d", count, maxHeld)
	}
	if p := at(last, "x"); p.path != fmt.Sprintf("many/%d/x", maxHeld+1) || p.dir != m.held {
		t.Errorf("a directory beyond the limit is %+v", p)
	}

	// Letting the guest go lets them all go.
	d.clear()
	d.mu.Lock()
	count = d.held
	d.mu.Unlock()
	if count != 0 {
		t.Errorf("%d directories held after the guest let go", count)
	}
}

// A share that is only read holds its directories too, and changes nothing.
func TestHeldReadOnly(t *testing.T) {
	if !holdDirs {
		t.Skip("the host's Dir has the server name its files by their paths")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := NewDir(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	var d device
	d.init("test", ReadOnlyFS(dir), Options{})
	defer d.clear()
	if d.holds == nil {
		t.Fatal("a read-only Dir holds no directories")
	}
	d.tree.RLock()
	defer d.tree.RUnlock()
	place, e := d.at(d.root, "a")
	if e != 0 {
		t.Fatal(e)
	}
	a, err := d.files.statAt(place)
	if err != nil {
		t.Fatal(err)
	}
	n := d.child(d.root, "a", &a)
	place, e = d.at(n, "new")
	if e != 0 || place.dir == nil {
		t.Fatalf("a name in a directory: %+v, %v", place, e)
	}
	if err := d.files.mkdirAt(place, 0o755, Owner{}); err != EROFS {
		t.Errorf("mkdir in a read-only share: %v", err)
	}
	if _, err := d.files.openAt(place, ReadWrite); err != EROFS {
		t.Errorf("an open to write in a read-only share: %v", err)
	}
}
