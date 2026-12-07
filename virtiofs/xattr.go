package virtiofs

import "strings"

// capsXattr is the attribute that gives a program privileges when it runs
// (setcap): what a write takes away.
const capsXattr = "security.capability"

// The most that a SETXATTR has after its header: a name, and a value of
// 64 KiB, the most that Linux has.
const maxXattrArgs = xattrInSize + 256 + 64<<10

// xattrs is the share's FS if it has extended attributes, and the node of
// a request for it.
func (r *request) xattrs() (XattrFS, *node, Errno) {
	x, ok := r.d.fs.(XattrFS)
	if !ok {
		return nil, nil, ENOSYS
	}
	n := r.d.node(r.node)
	if n == nil {
		return nil, nil, ESTALE
	}
	if len(r.args) < xattrInSize && r.opcode != opRemovexattr {
		return nil, nil, EINVAL
	}
	return x, n, 0
}

// sized answers with a value of which the kernel takes up to size bytes,
// or with the value's size where it asked for that (size 0).
func (r *request) sized(value []byte, size uint32) uint32 {
	if size == 0 {
		b := r.out[:8]
		le.PutUint32(b, uint32(len(value)))
		le.PutUint32(b[4:], 0)
		return r.reply(b)
	}
	if len(value) > int(size) {
		return r.fail(ERANGE)
	}
	return r.reply(value)
}

func (r *request) getxattr() uint32 {
	x, n, e := r.xattrs()
	if e != 0 {
		return r.fail(e)
	}
	// The name stays the node's while the tree is held. A node without
	// one has no attributes.
	r.d.tree.RLock()
	defer r.d.tree.RUnlock()
	path, e := r.d.path(n, "")
	switch {
	case e == ESTALE:
		return r.fail(ENODATA)
	case e != 0:
		return r.fail(e)
	}
	attr, _ := text(r.args[xattrInSize:])
	value, err := x.Xattr(path, attr)
	if err != nil {
		return r.fail(errno(err))
	}
	return r.sized(value, le.Uint32(r.args))
}

func (r *request) listxattr() uint32 {
	x, n, e := r.xattrs()
	if e != 0 {
		return r.fail(e)
	}
	r.d.tree.RLock()
	defer r.d.tree.RUnlock()
	path, e := r.d.path(n, "")
	switch {
	case e == ESTALE:
		return r.sized(nil, le.Uint32(r.args))
	case e != 0:
		return r.fail(e)
	}
	names, err := x.Xattrs(path)
	if err != nil {
		return r.fail(errno(err))
	}
	var list []byte
	for _, name := range names {
		// Only a privileged program sees these, as on a disk; root is
		// what the server can tell of privileges.
		if strings.HasPrefix(name, "trusted.") && r.uid != 0 {
			continue
		}
		list = append(append(list, name...), 0)
	}
	return r.sized(list, le.Uint32(r.args))
}

func (r *request) setxattr() uint32 {
	x, n, e := r.xattrs()
	if e != 0 {
		return r.fail(e)
	}
	r.d.tree.RLock()
	defer r.d.tree.RUnlock()
	path, e := r.d.path(n, "")
	if e != 0 {
		return r.fail(e)
	}
	size, flags := le.Uint32(r.args), le.Uint32(r.args[4:])
	attr, value := text(r.args[xattrInSize:])
	if uint32(len(value)) < size {
		return r.fail(EINVAL)
	}
	err := x.SetXattr(path, attr, value[:size], int(flags))
	if err != nil {
		return r.fail(errno(err))
	}
	if attr == capsXattr {
		r.d.capable(n)
	}
	return r.reply(nil)
}

func (r *request) removexattr() uint32 {
	x, n, e := r.xattrs()
	if e != 0 {
		return r.fail(e)
	}
	r.d.tree.RLock()
	defer r.d.tree.RUnlock()
	path, e := r.d.path(n, "")
	if e != 0 {
		return r.fail(e)
	}
	attr, _ := text(r.args)
	err := x.RemoveXattr(path, attr)
	if attr == capsXattr && (err == nil || errno(err) == ENODATA) {
		r.d.setCaps(n, capsNone)
	}
	if err != nil {
		return r.fail(errno(err))
	}
	return r.reply(nil)
}

// capable has the server know that a file has capabilities now, under
// every name that it has.
func (d *device) capable(n *node) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n.caps = capsSome
	if n.ino == 0 {
		return
	}
	for _, m := range d.nodes {
		if m.ino == n.ino {
			m.caps = capsSome
		}
	}
}

func (d *device) setCaps(n *node, c capsState) {
	d.mu.Lock()
	n.caps = c
	d.mu.Unlock()
}

// kill takes from a regular file what Linux takes from one that a program
// without CAP_FSETID writes or truncates, or that is given to another
// owner: set-user-ID, set-group-ID where the group may run the file, and
// its capabilities. The guest's kernel leaves it to the server
// (initKillPrivV2), which spares it asking for the file's capabilities at
// every write.
//
// The caller holds the tree for reading. place is the file's, with no path
// for a file that has no name, and n its node, if it has one yet.
func (r *request) kill(n *node, place at, file File) {
	d := r.d
	path := place.path
	var a Attr
	var err error
	switch f, ok := file.(interface{ Stat() (Attr, error) }); {
	case ok:
		a, err = f.Stat()
	case path != "":
		a, err = d.files.statAt(place)
	default:
		return
	}
	if err != nil || a.Mode&ModeType != ModeRegular {
		return
	}
	mode := a.Mode & 0o7777
	keep := mode &^ 0o4000
	if mode&0o2010 == 0o2010 {
		keep &^= 0o2000
	}
	if keep != mode {
		d.files.setAttrAt(place, file, SetAttr{Mode: &keep})
	}

	x, ok := d.fs.(XattrFS)
	if !ok || path == "" {
		return
	}
	caps := capsUnknown
	if n != nil {
		d.mu.Lock()
		caps = n.caps
		d.mu.Unlock()
	}
	if caps == capsUnknown {
		caps = capsNone
		if _, err := x.Xattr(path, capsXattr); err == nil {
			caps = capsSome
		}
	}
	if caps == capsSome {
		x.RemoveXattr(path, capsXattr)
	}
	if n != nil {
		d.setCaps(n, capsNone)
	}
}

// killWritten is kill for a file that a write went to.
func (r *request) killWritten(h *handle) {
	d := r.d
	d.tree.RLock()
	defer d.tree.RUnlock()
	place, e := d.at(h.node, "")
	if e != 0 {
		place = at{}
	}
	r.kill(h.node, place, h.file)
}
