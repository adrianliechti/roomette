package virtiofs

import "sync"

// A share that is only read (ReadOnlyFS, FromFS) has the guest's kernel open
// nothing: the server answers its first OPEN with ENOSYS, and from then on
// the kernel opens the share's files by itself and names the file in each
// request instead of an open file of the server's. That spares a program
// two requests for each file that it opens and closes, which is most of
// what reading a file that the guest has cached costs: twenty thousand
// opens, reads and closes of a small file take a tenth of the time.
//
// The server opens the files that the kernel reads, and keeps the last
// maxReaders of them open: readers. A program that opens a file of such a
// share to write it may, and its writes fail (EROFS), as does an open that
// truncates.

// maxReaders is how many files the server keeps open for a share that it
// opens nothing for: more than a few programs read at once, few enough that
// the host's limit on open files stays far.
const maxReaders = 64

// readers are the files that the server opened to read for the kernel, by
// the ids of their nodes.
type readers struct {
	mu sync.Mutex
	// +checklocks:mu
	files map[uint64]*reader
	// +checklocks:mu
	clock uint64
}

// A reader is an open file of a node.
type reader struct {
	file File
	// users is how many requests read it now, and used when one last did.
	users int
	used  uint64
	// gone is that it is no longer kept: the last user closes it.
	gone bool
}

// reader is an open file of a node to read, which the caller lets go of
// with done.
func (d *device) reader(n *node) (*reader, Errno) {
	rs := &d.readers
	rs.mu.Lock()
	if r := rs.files[n.id]; r != nil {
		rs.use(r)
		rs.mu.Unlock()
		return r, 0
	}
	rs.mu.Unlock()

	d.tree.RLock()
	place, e := d.at(n, "")
	var f File
	if e == 0 {
		var err error
		f, err = d.files.openAt(place, ReadOnly)
		e = errno(err)
	}
	d.tree.RUnlock()
	if e != 0 {
		return nil, e
	}
	// The name may be another file's by now.
	if s, ok := f.(interface{ Stat() (Attr, error) }); ok {
		if a, err := s.Stat(); err != nil || !n.is(&a) {
			f.Close()
			return nil, ESTALE
		}
	}

	rs.mu.Lock()
	r := rs.files[n.id]
	var closing []File
	if r != nil {
		// Another request opened it meanwhile.
		closing = append(closing, f)
		rs.use(r)
	} else {
		r = &reader{file: f}
		if rs.files == nil {
			rs.files = map[uint64]*reader{}
		}
		rs.files[n.id] = r
		// The new one is the most recently used.
		rs.use(r)
		for len(rs.files) > maxReaders {
			closing = rs.drop(rs.oldest(), closing)
		}
	}
	rs.mu.Unlock()
	for _, f := range closing {
		f.Close()
	}
	return r, 0
}

// use counts another user of a reader. The caller holds mu.
//
// +checklocks:rs.mu
func (rs *readers) use(r *reader) {
	r.users++
	rs.clock++
	r.used = rs.clock
}

// oldest is the id of the reader that was used least recently. The caller
// holds mu.
//
// +checklocks:rs.mu
func (rs *readers) oldest() uint64 {
	var id uint64
	var oldest *reader
	for i, r := range rs.files {
		if oldest == nil || r.used < oldest.used {
			id, oldest = i, r
		}
	}
	return id
}

// drop lets go of the reader of a node, and adds its file to closing if no
// request reads it. The caller holds mu.
//
// +checklocks:rs.mu
func (rs *readers) drop(id uint64, closing []File) []File {
	r := rs.files[id]
	if r == nil {
		return closing
	}
	delete(rs.files, id)
	r.gone = true
	if r.users == 0 {
		closing = append(closing, r.file)
	}
	return closing
}

// done is that a request no longer reads a reader's file.
func (d *device) done(r *reader) {
	rs := &d.readers
	rs.mu.Lock()
	r.users--
	last := r.gone && r.users == 0
	rs.mu.Unlock()
	if last {
		r.file.Close()
	}
}

// forgetReader lets go of the reader of a node that the kernel forgot.
func (d *device) forgetReader(id uint64) {
	rs := &d.readers
	rs.mu.Lock()
	closing := rs.drop(id, nil)
	rs.mu.Unlock()
	for _, f := range closing {
		f.Close()
	}
}

// clearReaders lets go of all readers.
func (d *device) clearReaders() {
	rs := &d.readers
	rs.mu.Lock()
	var closing []File
	for id := range rs.files {
		closing = rs.drop(id, closing)
	}
	rs.mu.Unlock()
	for _, f := range closing {
		f.Close()
	}
}
