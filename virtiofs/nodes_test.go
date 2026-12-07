package virtiofs

import "testing"

// The tree of nodes gives the FS the names that the kernel means by its
// ids, through renames, removals and what the kernel forgets.
func TestNodes(t *testing.T) {
	var d device
	d.init("test", nil, Options{})
	path := func(n *node, name string) string {
		t.Helper()
		d.tree.RLock()
		defer d.tree.RUnlock()
		p, e := d.path(n, name)
		if e != 0 {
			return e.Error()
		}
		return p
	}
	dir, file := Attr{Mode: ModeDir | 0o755}, Attr{Mode: ModeRegular | 0o644}
	a := d.child(d.root, "a", &dir)
	b := d.child(a, "b", &dir)
	f := d.child(b, "f", &file)
	for _, c := range []struct{ got, want string }{
		{path(d.root, ""), "."},
		{path(d.root, "x"), "x"},
		{path(a, ""), "a"},
		{path(b, "x"), "a/b/x"},
		{path(f, ""), "a/b/f"},
		{path(a, "x/y"), EINVAL.Error()},
		{path(a, ".."), EINVAL.Error()},
	} {
		if c.got != c.want {
			t.Errorf("path %q, not %q", c.got, c.want)
		}
	}
	if again := d.child(b, "f", &file); again != f || f.lookups != 2 {
		t.Errorf("a second lookup: node %d with %d lookups", again.id, f.lookups)
	}
	// Another file under the name is another node, and the first has no
	// name any more.
	other := d.child(b, "f", &dir)
	if other == f || path(f, "") != ESTALE.Error() || path(other, "") != "a/b/f" {
		t.Errorf("a directory in the place of the file: %q and %q", path(f, ""), path(other, ""))
	}
	numbered := Attr{Mode: ModeRegular, Ino: 7}
	g := d.child(a, "g", &numbered)
	numbered.Ino = 8
	if d.child(a, "g", &numbered) == g {
		t.Error("a file with another number is the same node")
	}

	// A rename takes what is below along, and what was there loses its name.
	c := d.child(d.root, "c", &dir)
	over := d.child(c, "b", &dir)
	d.move(a, "b", c, "b", false)
	if path(other, "") != "c/b/f" || path(over, "") != ESTALE.Error() || d.peek(a, "b") != 0 {
		t.Errorf("after the rename: %q, %q", path(other, ""), path(over, ""))
	}
	d.move(c, "b", d.root, "a", true)
	if path(b, "") != "a" || path(a, "") != "c/b" || path(other, "") != "a/f" {
		t.Errorf("after the exchange: %q, %q, %q", path(b, ""), path(a, ""), path(other, ""))
	}

	// A file that is removed is its open files, until the kernel forgets it.
	h := d.open(other, nil, 0)
	d.remove(b, "f")
	if path(other, "") != ESTALE.Error() || d.node(other.id) != other || d.handle(h.id) != h {
		t.Error("a removed file is not what it was")
	}
	if d.release(h.id) != h || d.handle(h.id) != nil {
		t.Error("the handle after its release")
	}
	d.forget(other.id, 1)
	if d.node(other.id) != nil {
		t.Error("a forgotten node is still there")
	}
	// What the kernel forgets takes the names below it along.
	d.forget(b.id, 1)
	if d.node(b.id) != nil || d.peek(d.root, "a") != 0 {
		t.Error("a forgotten directory is still there")
	}
	d.forget(rootID, 100)
	if d.node(rootID) != d.root {
		t.Error("the root was forgotten")
	}
}
