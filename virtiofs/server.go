package virtiofs

import (
	"bytes"
	"io"
	"sync"
	"time"

	"github.com/adrianliechti/roomette/internal/virtio"
)

// device is the virtio-fs device, and the FUSE server that the guest's
// kernel reaches through it.
//
// A CPU of the guest that adds a request to a queue notifies the device and
// gets its answer before the notification returns (Kick): the server works
// on the guest's CPUs, on as many as have requests, and what a request
// reads or writes it reads or writes in the guest's memory.
type device struct {
	tag string
	fs  FS
	// files is how the server names the files of fs: by an at, and to a
	// holder by the directories that it holds.
	files   atFS
	holds   holder
	timeout time.Duration
	// readOnly is a share that the kernel opens nothing of: the server
	// reads the files that it names (readers.go).
	readOnly bool
	readers  readers

	queues []*virtio.Queue
	work   sync.Pool

	// tree keeps a rename, which changes what many files are called, apart
	// from everything else that calls a file by its path.
	tree sync.RWMutex
	// mu is for the nodes and the handles.
	mu sync.Mutex
	// +checklocks:mu
	root *node
	// +checklocks:mu
	nodes map[uint64]*node
	// +checklocks:mu
	handles map[uint64]*handle
	// +checklocks:mu
	nextNode uint64
	// +checklocks:mu
	nextHandle uint64
	// held is how many directories the nodes hold.
	// +checklocks:mu
	held int
}

func (d *device) init(tag string, fs FS, o Options) {
	d.tag, d.fs, d.timeout = tag, fs, o.Timeout
	_, d.readOnly = fs.(readOnlyFS)
	d.files = atOf(fs)
	if h, ok := d.files.(holder); ok && holdDirs {
		d.holds = h
	}
	d.work.New = func() any { return new(work) }
	d.reset()
}

func (d *device) ID() uint32       { return virtio.IDFS }
func (d *device) Features() uint64 { return 0 }

// Config is the tag, and after it how many queues there are for requests.
func (d *device) Config() []byte {
	config := make([]byte, 40)
	copy(config[:36], d.tag)
	le.PutUint32(config[36:], 1)
	return config
}

// Queues: a request has a buffer for each of its pages, and the driver
// keeps the requests that find the queue full for later.
func (d *device) Queues() []uint16 { return []uint16{64, 512} }

func (d *device) Start(_ uint64, queues []*virtio.Queue, _ func()) { d.queues = queues }

// Serve has nothing to do: no request outlives the notification of it.
func (d *device) Serve() {}

// Stop closes what the guest had open: it is gone, or let go of the device.
func (d *device) Stop() {
	d.queues = nil
	d.clear()
}

// clear closes the guest's files and forgets what the guest knew.
func (d *device) clear() {
	for _, h := range d.reset() {
		if h.file != nil {
			h.file.Close()
		}
	}
	d.clearReaders()
}

// Kick answers the requests of a queue.
func (d *device) Kick(i int) {
	if i >= len(d.queues) {
		return
	}
	q := d.queues[i]
	w := d.work.Get().(*work)
	for q.Pop(&w.chain) {
		q.Push(w.chain.Head, d.serve(&w.chain, w.scratch[:]))
		q.Interrupt()
	}
	d.work.Put(w)
}

// work is what it takes to answer the requests of a queue, one after
// another: a chain, and room for the header and the arguments of a request
// that has them in more than one buffer.
type work struct {
	chain   virtio.Chain
	scratch [512]byte
}

// A request is one of the kernel's, while the server answers it.
type request struct {
	d *device
	inHeader
	// args is what follows the header, short of a write's data, which is
	// data: the guest's pages.
	args []byte
	data [][]byte
	// in is where the answer goes.
	in [][]byte
	// out is room for the answers that are a structure, of which statx's
	// is the largest.
	out [statxOutSize]byte
}

// The most that a request has after its header, a write's data aside: two
// names of a page each and a structure.
const maxArgs = 3 << 12

// serve answers one request and returns the answer's length.
func (d *device) serve(c *virtio.Chain, scratch []byte) uint32 {
	r := request{d: d, in: c.In}
	head := flat(c.Out, inHeaderSize, scratch)
	if head == nil {
		return 0
	}
	r.decode(head)
	rest := virtio.Skip(c.Out, inHeaderSize)
	size := min(virtio.Size(rest), max(int(r.length)-inHeaderSize, 0))
	limit := maxArgs
	if r.opcode == opSetxattr {
		limit = maxXattrArgs
	}
	switch {
	case r.opcode == opWrite:
		if r.args = flat(rest, writeInSize, scratch); r.args == nil {
			return r.fail(EINVAL)
		}
		r.data = virtio.Skip(rest, writeInSize)
	case size > limit:
		return r.fail(EINVAL)
	default:
		r.args = flat(rest, size, scratch)
	}

	switch r.opcode {
	case opLookup:
		return r.lookup()
	case opForget:
		if len(r.args) >= 8 {
			d.forget(r.node, le.Uint64(r.args))
		}
		return 0
	case opBatchForget:
		r.batchForget()
		return 0
	case opGetattr:
		return r.getattr()
	case opStatx:
		return r.statx()
	case opSetattr:
		return r.setattr()
	case opReadlink:
		return r.readlink()
	case opSymlink:
		return r.symlink()
	case opMknod:
		return r.mknod()
	case opMkdir:
		return r.mkdir()
	case opUnlink, opRmdir:
		return r.unlink()
	case opRename:
		return r.rename(8, 0)
	case opRename2:
		if len(r.args) < 16 {
			return r.fail(EINVAL)
		}
		return r.rename(16, le.Uint32(r.args[8:]))
	case opLink:
		return r.link()
	case opOpen:
		return r.open()
	case opCreate:
		return r.create()
	case opTmpfile:
		return r.tmpfile()
	case opRead:
		return r.read()
	case opWrite:
		return r.write()
	case opRelease, opReleasedir:
		return r.release()
	case opFsync:
		return r.fsync()
	case opFsyncdir:
		return r.reply(nil)
	case opSyncfs:
		return r.syncfs()
	case opGetxattr:
		return r.getxattr()
	case opListxattr:
		return r.listxattr()
	case opSetxattr:
		return r.setxattr()
	case opRemovexattr:
		return r.removexattr()
	case opFallocate:
		return r.allocate()
	case opLseek:
		return r.lseek()
	case opCopyRange:
		return r.copyRange()
	case opOpendir:
		return r.opendir()
	case opReaddir:
		return r.readdir(false)
	case opReaddirplus:
		return r.readdir(true)
	case opStatfs:
		return r.statfs()
	case opInit:
		return r.init()
	case opDestroy:
		d.clear()
		return r.reply(nil)
	}
	// The kernel does the rest itself, or does without (fuse.go).
	return r.fail(ENOSYS)
}

// flat is the first n bytes of bufs as one slice: of the first buffer where
// that has them all, else a copy, in scratch if they fit. It is nil where
// bufs has fewer.
func flat(bufs [][]byte, n int, scratch []byte) []byte {
	if len(bufs) > 0 && len(bufs[0]) >= n {
		return bufs[0][:n:n]
	}
	if virtio.Size(bufs) < n {
		return nil
	}
	b := scratch
	if n > len(b) {
		b = make([]byte, n)
	}
	b = b[:n]
	at := 0
	for _, p := range bufs {
		if at += copy(b[at:], p); at == n {
			break
		}
	}
	return b
}

// span calls f with each piece of bufs between two offsets, in order, until
// f returns false.
func span(bufs [][]byte, from, to int, f func(p []byte) bool) {
	at := 0
	for _, b := range bufs {
		lo, hi := max(from-at, 0), min(to-at, len(b))
		at += len(b)
		if lo < hi && !f(b[lo:hi]) {
			return
		}
		if at >= to {
			return
		}
	}
}

// put copies p to an offset of bufs and says whether there was room.
func put(bufs [][]byte, offset int, p []byte) bool {
	n := 0
	span(bufs, offset, offset+len(p), func(b []byte) bool {
		n += copy(b, p[n:])
		return true
	})
	return n == len(p)
}

// header writes the answer's header, for an answer with n bytes after it,
// and returns the answer's length.
func (r *request) header(e Errno, n int) uint32 {
	var h [outHeaderSize]byte
	le.PutUint32(h[:], uint32(outHeaderSize+n))
	le.PutUint32(h[4:], uint32(-int32(e)))
	le.PutUint64(h[8:], r.unique)
	if !put(r.in, 0, h[:]) {
		return 0
	}
	return uint32(outHeaderSize + n)
}

// fail answers with an error.
func (r *request) fail(e Errno) uint32 { return r.header(e, 0) }

// reply answers with a structure, or with nothing but that it went well.
func (r *request) reply(p []byte) uint32 {
	if !put(r.in, outHeaderSize, p) {
		return r.fail(EIO)
	}
	return r.header(0, len(p))
}

// text is the string at the start of b that a zero ends, and what follows
// the zero.
func text(b []byte) (string, []byte) {
	name, rest, _ := bytes.Cut(b, []byte{0})
	return string(name), rest
}

// owner is whom the request is made for.
func (r *request) owner() Owner { return Owner{UID: r.uid, GID: r.gid} }

// entry answers with the file under a name in a directory, which the kernel
// knows by the answer's id from then on.
func (r *request) entry(parent *node, name string, place at) uint32 {
	a, err := r.d.files.statAt(place)
	if err != nil {
		return r.fail(errno(err))
	}
	return r.found(parent, name, &a)
}

// found answers with the file under a name in a directory, which is like a.
func (r *request) found(parent *node, name string, a *Attr) uint32 {
	n := r.d.child(parent, name, a)
	b := r.out[:entryOutSize]
	putEntry(b, n.id, a, r.d.timeout)
	if !put(r.in, outHeaderSize, b) {
		r.d.forget(n.id, 1)
		return r.fail(EIO)
	}
	return r.header(0, len(b))
}

func (r *request) lookup() uint32 {
	d := r.d
	parent := d.node(r.node)
	if parent == nil {
		return r.fail(ESTALE)
	}
	name, _ := text(r.args)
	d.tree.RLock()
	defer d.tree.RUnlock()
	place, e := d.at(parent, name)
	if e != 0 {
		return r.fail(e)
	}
	a, err := d.files.statAt(place)
	if err != nil {
		e := errno(err)
		if e != ENOENT || d.timeout <= 0 {
			return r.fail(e)
		}
		// No file is an answer too, which holds as long as one would.
		b := r.out[:entryOutSize]
		clear(b)
		s, n := split(d.timeout)
		le.PutUint64(b[16:], s)
		le.PutUint32(b[32:], n)
		return r.reply(b)
	}
	return r.found(parent, name, &a)
}

func (r *request) batchForget() {
	if len(r.args) < 8 {
		return
	}
	list := r.args[8:]
	for count := le.Uint32(r.args); count > 0 && len(list) >= 16; count-- {
		r.d.forget(le.Uint64(list), le.Uint64(list[8:]))
		list = list[16:]
	}
}

// births is an FS that knows when its files were made only when it is
// asked: Dir on Linux, which takes another system call for it.
type births interface {
	birth(name string) time.Time
}

// stat is a node's attributes: those of the file under its name, if that is
// the node's file still, else what an open file of the node says, and then
// nameless. With birth they have when the file was made, where the FS
// knows.
func (d *device) stat(n *node, birth bool) (a Attr, nameless bool, e Errno) {
	d.tree.RLock()
	var place at
	place, e = d.at(n, "")
	if e == 0 {
		var err error
		if a, err = d.files.statAt(place); err != nil {
			e = errno(err)
		} else if !n.is(&a) {
			e = ESTALE
		} else if birth && a.Btime.IsZero() {
			a.Btime = d.files.birthAt(place)
		}
	}
	d.tree.RUnlock()
	if e == ENOENT || e == ESTALE {
		if f, ok := d.file(n).(interface{ Stat() (Attr, error) }); ok {
			a, err := f.Stat()
			return a, true, errno(err)
		}
	}
	return a, false, e
}

// noLinks has attributes that putAttr stored say that the file has no name,
// where it has none: a file without a name has no links, not Attr's 1 for 0.
func noLinks(attr []byte, a *Attr, nameless bool) {
	if nameless && a.Nlink == 0 {
		le.PutUint32(attr[64:], 0)
	}
}

func (r *request) attr(n *node) uint32 {
	a, nameless, e := r.d.stat(n, false)
	if e != 0 {
		return r.fail(e)
	}
	b := r.out[:attrOutSize]
	putAttrOut(b, n.id, &a, r.d.timeout)
	noLinks(b[16:], &a, nameless)
	return r.reply(b)
}

func (r *request) getattr() uint32 {
	n := r.d.node(r.node)
	if n == nil {
		return r.fail(ESTALE)
	}
	return r.attr(n)
}

// statx is GETATTR with the time that the file was made: what the kernel
// asks when a program wants that time (statx(2) with STATX_BTIME).
func (r *request) statx() uint32 {
	n := r.d.node(r.node)
	if n == nil {
		return r.fail(ESTALE)
	}
	if len(r.args) < statxInSize {
		return r.fail(EINVAL)
	}
	a, nameless, e := r.d.stat(n, true)
	if e != 0 {
		return r.fail(e)
	}
	b := r.out[:statxOutSize]
	putStatx(b, n.id, &a, r.d.timeout)
	if nameless && a.Nlink == 0 {
		le.PutUint32(b[32+16:], 0)
	}
	return r.reply(b)
}

func (r *request) setattr() uint32 {
	d := r.d
	n := d.node(r.node)
	if n == nil {
		return r.fail(ESTALE)
	}
	if len(r.args) < 88 {
		return r.fail(EINVAL)
	}
	b := r.args
	valid := le.Uint32(b)
	var set SetAttr
	var mode, uid, gid uint32
	var size uint64
	var atime, mtime time.Time
	if valid&setMode != 0 {
		mode = le.Uint32(b[68:]) & 0o7777
		set.Mode = &mode
	}
	if valid&setUID != 0 {
		uid = le.Uint32(b[76:])
		set.UID = &uid
	}
	if valid&setGID != 0 {
		gid = le.Uint32(b[80:])
		set.GID = &gid
	}
	if valid&setSize != 0 {
		size = le.Uint64(b[16:])
		set.Size = &size
	}
	if valid&setAtime != 0 {
		atime = time.Unix(int64(le.Uint64(b[32:])), int64(le.Uint32(b[56:])))
		if valid&setAtimeNow != 0 {
			atime = time.Now()
		}
		set.Atime = &atime
	}
	if valid&setMtime != 0 {
		mtime = time.Unix(int64(le.Uint64(b[40:])), int64(le.Uint32(b[60:])))
		if valid&setMtimeNow != 0 {
			mtime = time.Now()
		}
		set.Mtime = &mtime
	}
	// The program's own open file, if the change is through one.
	var file File
	if valid&setHandle != 0 {
		if h := d.handle(le.Uint64(b[8:])); h != nil {
			file = h.file
		}
	}
	d.tree.RLock()
	place, e := d.at(n, "")
	if e == ESTALE {
		// A file without a name is changed through an open file of it.
		if file == nil {
			file = d.file(n)
		}
		if file != nil {
			place, e = at{}, 0
		}
	}
	if e == 0 {
		e = errno(d.files.setAttrAt(place, file, set))
	}
	if e == 0 && valid&setKill != 0 {
		r.kill(n, place, file)
	}
	d.tree.RUnlock()
	if e != 0 {
		return r.fail(e)
	}
	return r.attr(n)
}

func (r *request) readlink() uint32 {
	d := r.d
	n := d.node(r.node)
	if n == nil {
		return r.fail(ESTALE)
	}
	d.tree.RLock()
	place, e := d.at(n, "")
	var target string
	if e == 0 {
		var err error
		target, err = d.files.readlinkAt(place)
		e = errno(err)
	}
	d.tree.RUnlock()
	if e != 0 {
		return r.fail(e)
	}
	if !put(r.in, outHeaderSize, []byte(target)) {
		return r.fail(ENAMETOOLONG)
	}
	return r.header(0, len(target))
}

// add is the requests that make a file in a directory: f makes it where it
// is told, and the answer is the new file.
func (r *request) add(name string, f func(place at) error) uint32 {
	d := r.d
	parent := d.node(r.node)
	if parent == nil {
		return r.fail(ESTALE)
	}
	d.tree.RLock()
	defer d.tree.RUnlock()
	place, e := d.at(parent, name)
	if e != 0 {
		return r.fail(e)
	}
	if err := f(place); err != nil {
		return r.fail(errno(err))
	}
	return r.entry(parent, name, place)
}

func (r *request) symlink() uint32 {
	name, rest := text(r.args)
	target, _ := text(rest)
	return r.add(name, func(place at) error { return r.d.files.symlinkAt(target, place, r.owner()) })
}

func (r *request) mknod() uint32 {
	if len(r.args) < 16 {
		return r.fail(EINVAL)
	}
	mode, rdev := le.Uint32(r.args), le.Uint32(r.args[4:])
	name, _ := text(r.args[16:])
	switch mode & ModeType {
	case ModeRegular, ModeFIFO, ModeSocket, ModeChar, ModeBlock:
	default:
		return r.fail(EINVAL)
	}
	return r.add(name, func(place at) error { return r.d.files.mknodAt(place, mode, rdev, r.owner()) })
}

func (r *request) mkdir() uint32 {
	if len(r.args) < 8 {
		return r.fail(EINVAL)
	}
	mode := le.Uint32(r.args) & 0o7777
	name, _ := text(r.args[8:])
	return r.add(name, func(place at) error { return r.d.files.mkdirAt(place, mode, r.owner()) })
}

func (r *request) link() uint32 {
	if len(r.args) < 8 {
		return r.fail(EINVAL)
	}
	d := r.d
	file, parent := d.node(le.Uint64(r.args)), d.node(r.node)
	if file == nil || parent == nil {
		return r.fail(ESTALE)
	}
	name, _ := text(r.args[8:])
	d.tree.RLock()
	defer d.tree.RUnlock()
	place, e := d.at(parent, name)
	if e != 0 {
		return r.fail(e)
	}
	path := place.path
	from, e := d.path(file, "")
	switch {
	case e == ESTALE:
		// A file without a name, as one of TempFile, gets one through its
		// open file, and the kernel keeps the file's id for it.
		f, ok := d.file(file).(interface{ Link(string) error })
		if !ok {
			return r.fail(ESTALE)
		}
		if err := f.Link(path); err != nil {
			return r.fail(errno(err))
		}
		d.place(file, parent, name)
	case e != 0:
		return r.fail(e)
	default:
		if err := d.fs.Link(from, path); err != nil {
			return r.fail(errno(err))
		}
	}
	return r.entry(parent, name, place)
}

func (r *request) unlink() uint32 {
	d := r.d
	parent := d.node(r.node)
	if parent == nil {
		return r.fail(ESTALE)
	}
	name, _ := text(r.args)
	d.tree.RLock()
	defer d.tree.RUnlock()
	place, e := d.at(parent, name)
	if e != 0 {
		return r.fail(e)
	}
	var err error
	if r.opcode == opRmdir {
		err = d.files.rmdirAt(place)
	} else {
		err = d.files.unlinkAt(place)
	}
	if err != nil {
		return r.fail(errno(err))
	}
	// A file that programs of the guest have open goes on without a name.
	d.remove(parent, name)
	return r.reply(nil)
}

// rename is RENAME and RENAME2, whose names begin at an offset.
func (r *request) rename(names int, flags uint32) uint32 {
	d := r.d
	if len(r.args) < names {
		return r.fail(EINVAL)
	}
	from, to := d.node(r.node), d.node(le.Uint64(r.args))
	if from == nil || to == nil {
		return r.fail(ESTALE)
	}
	name, rest := text(r.args[names:])
	toName, _ := text(rest)
	d.tree.Lock()
	defer d.tree.Unlock()
	path, e := d.path(from, name)
	if e != 0 {
		return r.fail(e)
	}
	toPath, e := d.path(to, toName)
	if e != 0 {
		return r.fail(e)
	}
	if err := d.fs.Rename(path, toPath, flags); err != nil {
		return r.fail(errno(err))
	}
	d.move(from, name, to, toName, flags&RenameExchange != 0)
	return r.reply(nil)
}

// opened answers with a handle.
func (r *request) opened(b []byte, h *handle, flags uint32) {
	le.PutUint64(b, h.id)
	le.PutUint32(b[8:], flags)
	le.PutUint32(b[12:], 0)
}

func (r *request) open() uint32 {
	d := r.d
	if d.readOnly {
		// The kernel opens the share's files itself from now on.
		return r.fail(ENOSYS)
	}
	n := d.node(r.node)
	if n == nil {
		return r.fail(ESTALE)
	}
	if len(r.args) < 8 {
		return r.fail(EINVAL)
	}
	flags := OpenFlags(le.Uint32(r.args))
	d.tree.RLock()
	place, e := d.at(n, "")
	var f File
	if e == 0 {
		var err error
		f, err = d.files.openAt(place, flags)
		e = errno(err)
	}
	if e == 0 && flags&Truncate != 0 && le.Uint32(r.args[4:])&openKill != 0 {
		r.kill(n, place, f)
	}
	d.tree.RUnlock()
	if e != 0 {
		return r.fail(e)
	}
	b := r.out[:openOutSize]
	r.opened(b, d.open(n, f, flags), openKeepCache)
	return r.reply(b)
}

func (r *request) create() uint32 {
	d := r.d
	parent := d.node(r.node)
	if parent == nil {
		return r.fail(ESTALE)
	}
	if len(r.args) < 16 {
		return r.fail(EINVAL)
	}
	flags, mode := OpenFlags(le.Uint32(r.args)), le.Uint32(r.args[4:])&0o7777
	name, _ := text(r.args[16:])
	d.tree.RLock()
	defer d.tree.RUnlock()
	place, e := d.at(parent, name)
	if e != 0 {
		return r.fail(e)
	}
	f, err := d.files.createAt(place, flags, mode, r.owner())
	if err != nil && errno(err) == EEXIST && flags&Exclusive == 0 {
		// Made since the kernel looked.
		f, err = d.files.openAt(place, flags)
		if err == nil && flags&Truncate != 0 && le.Uint32(r.args[12:])&openKill != 0 {
			r.kill(nil, place, f)
		}
	}
	if err != nil {
		return r.fail(errno(err))
	}
	a, err := d.files.statAt(place)
	if err != nil {
		f.Close()
		return r.fail(errno(err))
	}
	n := d.child(parent, name, &a)
	b := r.out[:entryOutSize+openOutSize]
	putEntry(b, n.id, &a, d.timeout)
	r.opened(b[entryOutSize:], d.open(n, f, flags), openKeepCache)
	return r.reply(b)
}

// tmpfile makes a file without a name in a directory, for O_TMPFILE: what
// CREATE answers, of a node that has no place in the tree until the guest
// links the file (link). The kernel asks with the name "/".
func (r *request) tmpfile() uint32 {
	d := r.d
	t, ok := d.fs.(interface {
		TempFile(dir string, flags OpenFlags, mode uint32, as Owner) (File, error)
	})
	if !ok {
		return r.fail(ENOSYS)
	}
	parent := d.node(r.node)
	if parent == nil {
		return r.fail(ESTALE)
	}
	if len(r.args) < 16 {
		return r.fail(EINVAL)
	}
	flags, mode := OpenFlags(le.Uint32(r.args)), le.Uint32(r.args[4:])&0o7777
	d.tree.RLock()
	path, e := d.path(parent, "")
	var f File
	if e == 0 {
		var err error
		f, err = t.TempFile(path, flags, mode, r.owner())
		e = errno(err)
	}
	d.tree.RUnlock()
	if e != 0 {
		return r.fail(e)
	}
	var a Attr
	err := error(EIO)
	if s, ok := f.(interface{ Stat() (Attr, error) }); ok {
		a, err = s.Stat()
	}
	if err != nil {
		f.Close()
		return r.fail(errno(err))
	}
	n := d.nameless(&a)
	b := r.out[:entryOutSize+openOutSize]
	putEntry(b, n.id, &a, d.timeout)
	noLinks(b[40:], &a, true)
	r.opened(b[entryOutSize:], d.open(n, f, flags), openKeepCache)
	return r.reply(b)
}

// io is the handle, offset and size that a read or a write begins with.
func (r *request) io() (*handle, int64, int, Errno) {
	if len(r.args) < 20 {
		return nil, 0, 0, EINVAL
	}
	h := r.d.handle(le.Uint64(r.args))
	if h == nil {
		return nil, 0, 0, EBADF
	}
	return h, int64(le.Uint64(r.args[8:])), int(le.Uint32(r.args[16:])), 0
}

// read reads from the host's file into the guest's pages.
func (r *request) read() uint32 {
	if len(r.args) < 20 {
		return r.fail(EINVAL)
	}
	f, done, e := r.file(0)
	if e != 0 {
		return r.fail(e)
	}
	defer done()
	offset, size := int64(le.Uint64(r.args[8:])), int(le.Uint32(r.args[16:]))
	total := 0
	var err error
	span(r.in, outHeaderSize, outHeaderSize+size, func(p []byte) bool {
		n, e := f.ReadAt(p, offset+int64(total))
		total += n
		if e != nil && e != io.EOF {
			err = e
		}
		return e == nil && n == len(p)
	})
	if err != nil && total == 0 {
		return r.fail(errno(err))
	}
	return r.header(0, total)
}

// write writes the guest's pages to the host's file. A file that was opened
// to append is written at its end as the host has it, which the kernel may
// not know: the host's programs append too. Such a write is one write of
// the host, so that it stays in one piece among theirs. What the kernel
// writes of a mapped file's pages has its place, whichever open file it
// comes through.
func (r *request) write() uint32 {
	if r.d.readOnly {
		return r.fail(EROFS)
	}
	h, offset, size, e := r.io()
	if e == 0 && h.file == nil {
		e = EBADF
	}
	if e != 0 {
		return r.fail(e)
	}
	if le.Uint32(r.args[20:])&writeKill != 0 {
		r.killWritten(h)
	}
	total := 0
	var err error
	if end, ok := h.file.(interface{ Append([]byte) (int, error) }); ok && h.flags&Append != 0 && le.Uint32(r.args[20:])&writeCache == 0 {
		if p := flat(r.data, size, nil); p != nil || size == 0 {
			total, err = end.Append(p)
		} else {
			err = EIO
		}
	} else {
		span(r.data, 0, size, func(p []byte) bool {
			n, e := h.file.WriteAt(p, offset+int64(total))
			total += n
			err = e
			return e == nil && n == len(p)
		})
	}
	if err != nil && total == 0 {
		return r.fail(errno(err))
	}
	b := r.out[:8]
	le.PutUint32(b, uint32(total))
	le.PutUint32(b[4:], 0)
	return r.reply(b)
}

func (r *request) release() uint32 {
	if len(r.args) < 8 {
		return r.fail(EINVAL)
	}
	if h := r.d.release(le.Uint64(r.args)); h != nil && h.file != nil {
		h.file.Close()
	}
	return r.reply(nil)
}

func (r *request) fsync() uint32 {
	if len(r.args) < 8 {
		return r.fail(EINVAL)
	}
	if r.d.readOnly {
		// Nothing was written.
		return r.reply(nil)
	}
	h := r.d.handle(le.Uint64(r.args))
	if h == nil || h.file == nil {
		return r.fail(EBADF)
	}
	if err := h.file.Sync(); err != nil {
		return r.fail(errno(err))
	}
	return r.reply(nil)
}

// syncfs has what the guest wrote to the share reach its storage: the
// kernel wrote its pages before it asks.
func (r *request) syncfs() uint32 {
	s, ok := r.d.fs.(interface{ Sync() error })
	if !ok {
		return r.fail(ENOSYS)
	}
	if err := s.Sync(); err != nil {
		return r.fail(errno(err))
	}
	return r.reply(nil)
}

// file is the open file of the handle in the request's arguments, and what
// to call when the request is done with it. On a share that the kernel
// opens nothing of, the handle is 0, and the file is the server's own of
// the node that the request names (readers.go).
func (r *request) file(at int) (File, func(), Errno) {
	id := le.Uint64(r.args[at:])
	if id == 0 && r.d.readOnly {
		n := r.d.node(r.node)
		if n == nil {
			return nil, nil, ESTALE
		}
		rd, e := r.d.reader(n)
		if e != 0 {
			return nil, nil, e
		}
		return rd.file, func() { r.d.done(rd) }, 0
	}
	h := r.d.handle(id)
	if h == nil || h.file == nil {
		return nil, nil, EBADF
	}
	return h.file, func() {}, 0
}

// allocate is fallocate(2): the kernel sends the modes that the File's
// Allocate takes, and none else.
func (r *request) allocate() uint32 {
	if len(r.args) < allocateSize {
		return r.fail(EINVAL)
	}
	if r.d.readOnly {
		return r.fail(EROFS)
	}
	f, done, e := r.file(0)
	if e != 0 {
		return r.fail(e)
	}
	defer done()
	a, ok := f.(interface {
		Allocate(mode uint32, offset, length int64) error
	})
	if !ok {
		return r.fail(ENOSYS)
	}
	offset, length, mode := int64(le.Uint64(r.args[8:])), int64(le.Uint64(r.args[16:])), le.Uint32(r.args[24:])
	if offset < 0 || length <= 0 {
		return r.fail(EINVAL)
	}
	if err := a.Allocate(mode, offset, length); err != nil {
		return r.fail(errno(err))
	}
	return r.reply(nil)
}

// lseek is for SEEK_DATA and SEEK_HOLE alone: the kernel knows where the
// rest goes.
func (r *request) lseek() uint32 {
	if len(r.args) < lseekInSize {
		return r.fail(EINVAL)
	}
	f, done, e := r.file(0)
	if e != 0 {
		return r.fail(e)
	}
	defer done()
	s, ok := f.(interface {
		SeekData(offset int64, whence int) (int64, error)
	})
	if !ok {
		return r.fail(ENOSYS)
	}
	offset, whence := int64(le.Uint64(r.args[8:])), int(le.Uint32(r.args[16:]))
	if offset < 0 || (whence != SeekData && whence != SeekHole) {
		return r.fail(EINVAL)
	}
	at, err := s.SeekData(offset, whence)
	if err != nil {
		return r.fail(errno(err))
	}
	b := r.out[:8]
	le.PutUint64(b, uint64(at))
	return r.reply(b)
}

// copyMax is the most that one request copies: a copy holds the guest's CPU
// that asks for it, and a program that copies more asks again.
const copyMax = 64 << 20

// copyRange is copy_file_range(2) between two open files of the share:
// the host copies, and the data does not pass through the guest.
func (r *request) copyRange() uint32 {
	if len(r.args) < copyInSize {
		return r.fail(EINVAL)
	}
	if r.d.readOnly {
		return r.fail(EROFS)
	}
	src, srcDone, e := r.file(0)
	if e != 0 {
		return r.fail(e)
	}
	defer srcDone()
	dst, dstDone, e := r.file(24)
	if e != 0 {
		return r.fail(e)
	}
	defer dstDone()
	srcOffset, offset := int64(le.Uint64(r.args[8:])), int64(le.Uint64(r.args[32:]))
	n, flags := min(le.Uint64(r.args[40:]), copyMax), le.Uint64(r.args[48:])
	if srcOffset < 0 || offset < 0 || flags != 0 {
		return r.fail(EINVAL)
	}
	var done int64
	var err error
	if c, ok := dst.(interface {
		CopyFrom(src File, srcOffset, offset, n int64) (int64, error)
	}); ok {
		done, err = c.CopyFrom(src, srcOffset, offset, int64(n))
	} else {
		done, err = copyRange(dst, src, offset, srcOffset, int64(n))
	}
	if err != nil && done == 0 {
		return r.fail(errno(err))
	}
	b := r.out[:8]
	le.PutUint32(b, uint32(done))
	le.PutUint32(b[4:], 0)
	return r.reply(b)
}

// copyBuffers are what copyRange copies through.
var copyBuffers = sync.Pool{New: func() any { return new([1 << 20]byte) }}

// copyRange copies up to n bytes of src at srcOffset to dst at offset with
// ReadAt and WriteAt, until src ends.
func copyRange(dst, src File, offset, srcOffset, n int64) (int64, error) {
	buf := copyBuffers.Get().(*[1 << 20]byte)
	defer copyBuffers.Put(buf)
	var done int64
	for done < n {
		m, err := src.ReadAt(buf[:min(n-done, int64(len(buf)))], srcOffset+done)
		if m > 0 {
			w, werr := dst.WriteAt(buf[:m], offset+done)
			done += int64(w)
			if werr != nil {
				return done, werr
			}
		}
		if err == io.EOF || (err == nil && m == 0) {
			return done, nil
		}
		if err != nil {
			return done, err
		}
	}
	return done, nil
}

func (r *request) opendir() uint32 {
	n := r.d.node(r.node)
	if n == nil {
		return r.fail(ESTALE)
	}
	// With a timeout, the kernel keeps what it read of the directory
	// until the directory's time says that it changed.
	var flags uint32
	if r.d.timeout > 0 {
		flags = openKeepCache | openCacheDir
	}
	b := r.out[:openOutSize]
	r.opened(b, r.d.open(n, nil, 0), flags)
	return r.reply(b)
}

// readdir answers with the entries of a directory from an offset on, as
// many as fit: ".", "..", and the files as they were when the guest began
// to read. With plus each comes with its attributes and counts as a lookup.
func (r *request) readdir(plus bool) uint32 {
	d := r.d
	h, offset, size, e := r.io()
	if e != 0 {
		return r.fail(e)
	}
	dir := h.node
	limit := min(size, virtio.Size(r.in)-outHeaderSize)
	if limit < 0 || offset < 0 {
		return r.fail(EINVAL)
	}

	d.tree.RLock()
	defer d.tree.RUnlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	place, e := d.within(dir)
	if e != 0 {
		return r.fail(e)
	}
	if !h.loaded || offset == 0 {
		entries, err := d.files.readDirAt(place)
		if err != nil {
			return r.fail(errno(err))
		}
		h.entries, h.loaded = entries, true
	}

	b := make([]byte, 0, limit)
	for i := uint64(offset); i < uint64(len(h.entries))+2; i++ {
		var entry Entry
		switch i {
		case 0, 1:
			// The directory and the one that it is in, which the kernel
			// knows already.
			of := dir
			if i == 1 && dir.parent != nil {
				of = dir.parent
			}
			entry = Entry{Name: [2]string{".", ".."}[i], Ino: of.ino, Mode: ModeDir}
			if entry.Ino == 0 {
				entry.Ino = of.id
			}
		default:
			entry = h.entries[i-2]
			if !valid(entry.Name) {
				continue
			}
		}
		if !plus {
			if entry.Ino == 0 {
				if entry.Ino = d.peek(dir, entry.Name); entry.Ino == 0 {
					entry.Ino = unknownIno
				}
			}
			var fit bool
			if b, fit = appendDirent(b, limit, entry.Name, entry.Ino, i+1, entry.Mode); !fit {
				break
			}
			continue
		}

		if len(b)+entryOutSize+(direntSize+len(entry.Name)+7)&^7 > limit {
			break
		}
		off := len(b)
		b = append(b, make([]byte, entryOutSize)...)
		if i >= 2 {
			// An entry without an id is one that the kernel asks about
			// when it needs to.
			if a, err := d.files.statAt(place.child(entry.Name)); err == nil {
				n := d.child(dir, entry.Name, &a)
				putEntry(b[off:], n.id, &a, d.timeout)
				if entry.Ino = a.Ino; entry.Ino == 0 {
					entry.Ino = n.id
				}
				entry.Mode = a.Mode
			}
		}
		if entry.Ino == 0 {
			entry.Ino = unknownIno
		}
		b, _ = appendDirent(b, limit, entry.Name, entry.Ino, i+1, entry.Mode)
	}
	return r.reply(b)
}

func (r *request) statfs() uint32 {
	s, err := r.d.fs.StatFS()
	if err != nil {
		return r.fail(errno(err))
	}
	if s.BlockSize == 0 {
		s.BlockSize = 4096
	}
	if s.NameLength == 0 {
		s.NameLength = 255
	}
	b := r.out[:statfsSize]
	clear(b)
	le.PutUint64(b, s.Blocks)
	le.PutUint64(b[8:], s.BlocksFree)
	le.PutUint64(b[16:], s.BlocksAvailable)
	le.PutUint64(b[24:], s.Files)
	le.PutUint64(b[32:], s.FilesFree)
	le.PutUint32(b[40:], s.BlockSize)
	le.PutUint32(b[44:], s.NameLength)
	le.PutUint32(b[48:], s.BlockSize)
	return r.reply(b)
}

// init answers the kernel's first request: a guest mounts the share.
func (r *request) init() uint32 {
	d := r.d
	if len(r.args) < 16 {
		return r.fail(EINVAL)
	}
	major, flags := le.Uint32(r.args), le.Uint32(r.args[12:])
	if major != protocolMajor {
		return r.fail(EINVAL)
	}
	// What an earlier mount left is no longer anyone's.
	d.clear()

	want := uint32(initAsyncRead | initBigWrites | initAutoInval | initAsyncDIO |
		initParallelDirops | initMaxPages | initKillPrivV2)
	if !d.readOnly {
		// A share that the kernel does not open truncates with SETATTR,
		// which a share that is only read refuses.
		want |= initAtomicTrunc
	}
	if d.timeout > 0 {
		// What the kernel may keep, it is worth giving it ahead of time.
		want |= initReaddirplus | initReaddirplusAuto | initCacheSymlinks
	}
	b := r.out[:initOutSize]
	clear(b)
	le.PutUint32(b, protocolMajor)
	le.PutUint32(b[4:], protocolMinor)
	le.PutUint32(b[8:], min(le.Uint32(r.args[8:]), readAhead))
	le.PutUint32(b[12:], want&flags)
	le.PutUint32(b[20:], maxWrite)
	le.PutUint32(b[24:], 1) // times to the nanosecond
	le.PutUint16(b[28:], maxPages)
	return r.reply(b)
}
