package virtiofs

import (
	"strings"
	"sync"
)

// rootID is the node id of a share's root, which the protocol fixes.
const rootID = 1

// A node is a file that the guest's kernel knows: what it calls by an id
// from the answer to a lookup on, until it forgets the id.
//
// The nodes are a tree, as the names of the files are, and a node's place in
// it is its name: the path that the FS gets. A node that lost its place (its
// file was removed, or renamed over, or the kernel forgot the directory that
// it was in) has no name any more and is good for what its open files do.
type node struct {
	id       uint64
	parent   *node
	name     string
	children map[string]*node
	// lookups is how many answers gave the kernel the id: it forgets as
	// many.
	lookups uint64
	// typ and ino are what the file was when the kernel got the id: its
	// type, and its number if the FS has numbers. Another file under the
	// name is another node.
	typ uint32
	ino uint64
	// files are the node's open files.
	files []*handle
	// caps is what the server knows of the file's capabilities, which a
	// write takes away (kill).
	caps capsState
}

// What the server knows of whether a file has capabilities
// (security.capability).
type capsState uint8

const (
	capsUnknown capsState = iota
	capsNone
	capsSome
)

// is says whether the file with these attributes is the node's.
func (n *node) is(a *Attr) bool {
	return n.typ == a.Mode&ModeType && (n.ino == 0 || a.Ino == 0 || n.ino == a.Ino)
}

// A handle is an open file or directory of the guest.
type handle struct {
	id    uint64
	node  *node
	file  File
	flags OpenFlags
	// A directory's entries, as they were when the guest began to read
	// it: a program that reads on gets each file once.
	mu sync.Mutex
	// +checklocks:mu
	loaded bool
	// +checklocks:mu
	entries []Entry
}

// reset is the tables as for a guest that mounts the share: the root and
// nothing open. It returns the files that were open.
func (d *device) reset() []*handle {
	d.mu.Lock()
	open := make([]*handle, 0, len(d.handles))
	for _, h := range d.handles {
		open = append(open, h)
	}
	d.root = &node{id: rootID, typ: ModeDir, lookups: 1}
	d.nodes = map[uint64]*node{rootID: d.root}
	d.handles = map[uint64]*handle{}
	d.nextNode, d.nextHandle = rootID, 0
	d.mu.Unlock()
	return open
}

// node is the node with an id, or nil.
func (d *device) node(id uint64) *node {
	d.mu.Lock()
	n := d.nodes[id]
	d.mu.Unlock()
	return n
}

// path is the name for the FS of a node, or with name of the file of that
// name in the node's directory. A node without a place has none: ESTALE.
// The name is the node's for as long as the tree is held.
//
// +checklocksread:d.tree
func (d *device) path(n *node, name string) (string, Errno) {
	if name != "" && !valid(name) {
		return "", EINVAL
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	size := len(name)
	for at := n; at != d.root; at = at.parent {
		if at.parent == nil {
			return "", ESTALE
		}
		size += len(at.name) + 1
	}
	if n == d.root {
		if name == "" {
			return ".", 0
		}
		return name, 0
	}
	if name == "" {
		size--
	}
	b := make([]byte, size)
	end := size
	if name != "" {
		end -= len(name)
		copy(b[end:], name)
		end--
		b[end] = '/'
	}
	for at := n; at != d.root; at = at.parent {
		end -= len(at.name)
		copy(b[end:], at.name)
		if end > 0 {
			end--
			b[end] = '/'
		}
	}
	return string(b), 0
}

// join is the path of a name in the directory of a path.
func join(dir, name string) string {
	if dir == "." {
		return name
	}
	return dir + "/" + name
}

// valid says whether a name is one file's in a directory.
func valid(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

// child is the node for the file with these attributes under a name in a
// directory, with one more lookup: the kernel gets its id. A node that was
// another file's loses the name.
func (d *device) child(parent *node, name string, a *Attr) *node {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := parent.children[name]
	if n != nil && !n.is(a) {
		d.detach(n)
		n = nil
	}
	if n == nil {
		d.nextNode++
		n = &node{id: d.nextNode, parent: parent, name: name, typ: a.Mode & ModeType, ino: a.Ino}
		if parent.children == nil {
			parent.children = map[string]*node{}
		}
		parent.children[name] = n
		d.nodes[n.id] = n
	}
	n.lookups++
	return n
}

// peek is the id of the node under a name in a directory, or 0.
func (d *device) peek(parent *node, name string) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n := parent.children[name]; n != nil {
		return n.id
	}
	return 0
}

// detach takes a node's place in the tree from it. The caller holds mu.
//
// +checklocks:d.mu
func (d *device) detach(n *node) {
	if n.parent == nil {
		return
	}
	if n.parent.children[n.name] == n {
		delete(n.parent.children, n.name)
	}
	n.parent = nil
}

// remove is detach for the file under a name in a directory: it is gone.
func (d *device) remove(parent *node, name string) {
	d.mu.Lock()
	if n := parent.children[name]; n != nil {
		d.detach(n)
	}
	d.mu.Unlock()
}

// forget takes count lookups from a node, and with the last of them the
// node: the kernel has no use for the id any more.
func (d *device) forget(id, count uint64) {
	d.mu.Lock()
	n := d.nodes[id]
	if n == nil || n == d.root {
		d.mu.Unlock()
		return
	}
	if n.lookups > count {
		n.lookups -= count
		d.mu.Unlock()
		return
	}
	// What is below it in the tree has no place without it.
	n.lookups = 0
	d.detach(n)
	delete(d.nodes, id)
	d.mu.Unlock()
	if d.readOnly {
		d.forgetReader(id)
	}
}

// nameless is the node for a file that has no name, as one of TempFile,
// with one lookup: the kernel gets its id, and the file may get a name
// later (place).
func (d *device) nameless(a *Attr) *node {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.nextNode++
	n := &node{id: d.nextNode, typ: a.Mode & ModeType, ino: a.Ino, lookups: 1}
	d.nodes[n.id] = n
	return n
}

// place gives a node that has no name one in a directory: what was under
// the name loses it.
func (d *device) place(n, parent *node, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if old := parent.children[name]; old != nil && old != n {
		d.detach(old)
	}
	d.link(n, parent, name)
}

// link puts a node under a name of a directory.
//
// +checklocks:d.mu
func (d *device) link(n, parent *node, name string) {
	if parent.children == nil {
		parent.children = map[string]*node{}
	}
	n.parent, n.name = parent, name
	parent.children[name] = n
}

// move follows a rename in the tree: the node under a name goes to another
// name, and what was there loses it, or with exchange takes the first name.
func (d *device) move(from *node, name string, to *node, toName string, exchange bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a, b := from.children[name], to.children[toName]
	if a != nil {
		delete(from.children, name)
	}
	if b != nil {
		delete(to.children, toName)
		if !exchange {
			b.parent = nil
		}
	}
	if a != nil {
		d.link(a, to, toName)
	}
	if exchange && b != nil {
		d.link(b, from, name)
	}
}

// open gives a node an open file or directory, and the handle an id.
func (d *device) open(n *node, f File, flags OpenFlags) *handle {
	h := &handle{node: n, file: f, flags: flags}
	d.mu.Lock()
	d.nextHandle++
	h.id = d.nextHandle
	d.handles[h.id] = h
	if f != nil {
		n.files = append(n.files, h)
	}
	d.mu.Unlock()
	return h
}

// handle is the open file with an id, or nil.
func (d *device) handle(id uint64) *handle {
	d.mu.Lock()
	h := d.handles[id]
	d.mu.Unlock()
	return h
}

// release ends a handle, and returns it for its file to be closed.
func (d *device) release(id uint64) *handle {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.handles[id]
	if h == nil {
		return nil
	}
	delete(d.handles, id)
	files := h.node.files
	for i, f := range files {
		if f == h {
			files[i] = files[len(files)-1]
			files[len(files)-1] = nil
			h.node.files = files[:len(files)-1]
			break
		}
	}
	return h
}

// file is an open file of a node, if it has one: what answers for a file
// that has no name any more.
func (d *device) file(n *node) File {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(n.files) == 0 {
		return nil
	}
	return n.files[0].file
}
