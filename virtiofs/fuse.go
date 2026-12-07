package virtiofs

import (
	"encoding/binary"
	"time"
)

// The FUSE protocol, as include/uapi/linux/fuse.h has it. The server speaks
// 7.39: what came after is the pass-through of files to the kernel's own
// and the kernel's requests over io_uring, neither of which a host across a
// virtqueue has a use for.
//
// The kernel does without what the server answers ENOSYS to, and does not
// ask for it again: the locks of files, which hold among the guest's
// programs, the flush at each close, the access checks, which it makes
// itself from the modes and owners, what an FS does not have, such as
// extended attributes or files without a name (O_TMPFILE), and the opens of
// a share that is only read: the server reads the file that a request
// names (readers.go).
const (
	protocolMajor = 7
	protocolMinor = 39
)

// The operations.
const (
	opLookup      = 1
	opForget      = 2
	opGetattr     = 3
	opSetattr     = 4
	opReadlink    = 5
	opSymlink     = 6
	opMknod       = 8
	opMkdir       = 9
	opUnlink      = 10
	opRmdir       = 11
	opRename      = 12
	opLink        = 13
	opOpen        = 14
	opRead        = 15
	opWrite       = 16
	opStatfs      = 17
	opRelease     = 18
	opFsync       = 20
	opSetxattr    = 21
	opGetxattr    = 22
	opListxattr   = 23
	opRemovexattr = 24
	opInit        = 26
	opOpendir     = 27
	opReaddir     = 28
	opReleasedir  = 29
	opFsyncdir    = 30
	opCreate      = 35
	opDestroy     = 38
	opBatchForget = 42
	opFallocate   = 43
	opReaddirplus = 44
	opRename2     = 45
	opLseek       = 46
	opCopyRange   = 47
	opSyncfs      = 50
	opTmpfile     = 51
	opStatx       = 52
)

// The sizes of the protocol's structures.
const (
	inHeaderSize  = 40
	outHeaderSize = 16
	attrSize      = 88
	entryOutSize  = 40 + attrSize
	attrOutSize   = 16 + attrSize
	openOutSize   = 16
	writeInSize   = 40
	initOutSize   = 64
	statfsSize    = 80
	direntSize    = 24
	xattrInSize   = 8
	allocateSize  = 32
	lseekInSize   = 24
	copyInSize    = 56
	statxInSize   = 24
	statxSize     = 256
	statxOutSize  = 32 + statxSize
)

// The flags of INIT that the server answers with.
const (
	initAsyncRead       = 1 << 0  // reads of one file at several offsets at once
	initAtomicTrunc     = 1 << 3  // O_TRUNC is OPEN's to do
	initBigWrites       = 1 << 5  // writes of more than a page
	initAutoInval       = 1 << 12 // cached data goes when the file's time or size changed
	initReaddirplus     = 1 << 13
	initReaddirplusAuto = 1 << 14 // READDIRPLUS only where it is likely to pay
	initAsyncDIO        = 1 << 15
	initParallelDirops  = 1 << 18 // lookups and reads of one directory at once
	initMaxPages        = 1 << 22
	initCacheSymlinks   = 1 << 23
	// The server takes set-user-ID, set-group-ID and capabilities from a
	// file that is written, truncated or given away, which spares the
	// kernel asking for the file's capabilities at every write.
	initKillPrivV2 = 1 << 28
)

// What the server tells the kernel of its limits: a request reads or writes
// up to 1 MiB, which is 256 pages, and so a request has up to 258 buffers.
const (
	maxPages  = 256
	maxWrite  = maxPages << 12
	readAhead = maxWrite
)

// The bits of SETATTR's valid, GETATTR's flags and OPEN's answer.
const (
	setMode     = 1 << 0
	setUID      = 1 << 1
	setGID      = 1 << 2
	setSize     = 1 << 3
	setAtime    = 1 << 4
	setMtime    = 1 << 5
	setHandle   = 1 << 6
	setAtimeNow = 1 << 7
	setMtimeNow = 1 << 8

	// A write of pages that the kernel had of a mapped file, not of what
	// a program writes now.
	writeCache = 1 << 0

	// The writer, the program that truncates or the owner that changes
	// is not to keep set-user-ID and set-group-ID (initKillPrivV2): of
	// WRITE's write_flags, SETATTR's valid and OPEN's and CREATE's
	// open_flags.
	writeKill = 1 << 2
	setKill   = 1 << 11
	openKill  = 1 << 0

	// The pages that the kernel has of a file stay over an open: they go
	// when the file's time or size says that it changed (initAutoInval).
	openKeepCache = 1 << 1
	// The kernel keeps what it read of a directory, until its time says
	// that it changed.
	openCacheDir = 1 << 3
)

// The bits of a statx's mask: the attributes that stat(2) has, and the time
// that the file was made.
const (
	statxBasic = 0x7ff
	statxBirth = 0x800
)

// unknownIno is the number in a directory's entry for a file whose number
// the FS does not say: not 0, which is an entry that is not there.
const unknownIno = 0xffffffff

var le = binary.LittleEndian

// An inHeader is what a request begins with.
type inHeader struct {
	length, opcode uint32
	unique, node   uint64
	uid, gid       uint32
}

func (h *inHeader) decode(b []byte) {
	h.length = le.Uint32(b)
	h.opcode = le.Uint32(b[4:])
	h.unique = le.Uint64(b[8:])
	h.node = le.Uint64(b[16:])
	h.uid = le.Uint32(b[24:])
	h.gid = le.Uint32(b[28:])
}

// split is a duration as the seconds and nanoseconds for which an answer
// holds.
func split(d time.Duration) (uint64, uint32) {
	if d <= 0 {
		return 0, 0
	}
	return uint64(d / time.Second), uint32(d % time.Second)
}

// clock is a time as the seconds and nanoseconds of a file's.
func clock(t time.Time) (uint64, uint32) {
	if t.IsZero() {
		return 0, 0
	}
	return uint64(t.Unix()), uint32(t.Nanosecond())
}

// counts is what the attributes say of a file's number, storage and names,
// with ino for a file whose FS has no numbers and what Attr's zeros stand
// for.
func counts(a *Attr, ino uint64) (uint64, uint64, uint32) {
	if a.Ino != 0 {
		ino = a.Ino
	}
	blocks, nlink := a.Blocks, a.Nlink
	if blocks == 0 {
		blocks = (a.Size + 511) / 512
	}
	if nlink == 0 {
		nlink = 1
	}
	return ino, blocks, nlink
}

// putAttr stores a fuse_attr, with ino for a file whose FS has no numbers.
func putAttr(b []byte, a *Attr, ino uint64) {
	ino, blocks, nlink := counts(a, ino)
	le.PutUint64(b, ino)
	le.PutUint64(b[8:], a.Size)
	le.PutUint64(b[16:], blocks)
	as, an := clock(a.Atime)
	ms, mn := clock(a.Mtime)
	cs, cn := clock(a.Ctime)
	le.PutUint64(b[24:], as)
	le.PutUint64(b[32:], ms)
	le.PutUint64(b[40:], cs)
	le.PutUint32(b[48:], an)
	le.PutUint32(b[52:], mn)
	le.PutUint32(b[56:], cn)
	le.PutUint32(b[60:], a.Mode)
	le.PutUint32(b[64:], nlink)
	le.PutUint32(b[68:], a.UID)
	le.PutUint32(b[72:], a.GID)
	le.PutUint32(b[76:], a.Rdev)
	le.PutUint32(b[80:], 4096) // the block size of the file's I/O
	le.PutUint32(b[84:], 0)
}

// putEntry stores a fuse_entry_out: a name is the node id, and that and
// the attributes hold for valid.
func putEntry(b []byte, id uint64, a *Attr, valid time.Duration) {
	s, n := split(valid)
	le.PutUint64(b, id)
	le.PutUint64(b[8:], 0) // the generation: an id names one file for good
	le.PutUint64(b[16:], s)
	le.PutUint64(b[24:], s)
	le.PutUint32(b[32:], n)
	le.PutUint32(b[36:], n)
	putAttr(b[40:], a, id)
}

// putAttrOut stores a fuse_attr_out.
func putAttrOut(b []byte, id uint64, a *Attr, valid time.Duration) {
	s, n := split(valid)
	le.PutUint64(b, s)
	le.PutUint32(b[8:], n)
	le.PutUint32(b[12:], 0)
	putAttr(b[16:], a, id)
}

// putStatx stores a fuse_statx_out: what putAttrOut has, and when the file
// was made if the FS knows.
func putStatx(b []byte, id uint64, a *Attr, valid time.Duration) {
	clear(b[:statxOutSize])
	s, n := split(valid)
	le.PutUint64(b, s)
	le.PutUint32(b[8:], n)
	x := b[32:]
	ino, blocks, nlink := counts(a, id)
	mask := uint32(statxBasic)
	if !a.Btime.IsZero() {
		mask |= statxBirth
	}
	le.PutUint32(x, mask)
	le.PutUint32(x[4:], 4096)
	le.PutUint32(x[16:], nlink)
	le.PutUint32(x[20:], a.UID)
	le.PutUint32(x[24:], a.GID)
	le.PutUint16(x[28:], uint16(a.Mode))
	le.PutUint64(x[32:], ino)
	le.PutUint64(x[40:], a.Size)
	le.PutUint64(x[48:], blocks)
	for i, t := range []time.Time{a.Atime, a.Btime, a.Ctime, a.Mtime} {
		s, n := clock(t)
		le.PutUint64(x[64+16*i:], s)
		le.PutUint32(x[72+16*i:], n)
	}
	// The device number as Linux encodes it in a dev_t of 32 bits.
	le.PutUint32(x[128:], a.Rdev>>8&0xfff)
	le.PutUint32(x[132:], a.Rdev&0xff|a.Rdev>>12&0xfff00)
}

// appendDirent adds a fuse_dirent to b, which has room for limit bytes, and
// says whether it fit. next is the offset to go on from after the entry.
func appendDirent(b []byte, limit int, name string, ino, next uint64, mode uint32) ([]byte, bool) {
	size := (direntSize + len(name) + 7) &^ 7
	if len(b)+size > limit {
		return b, false
	}
	at := len(b)
	b = append(b, make([]byte, size)...)
	le.PutUint64(b[at:], ino)
	le.PutUint64(b[at+8:], next)
	le.PutUint32(b[at+16:], uint32(len(name)))
	le.PutUint32(b[at+20:], mode&ModeType>>12)
	copy(b[at+direntSize:], name)
	return b, true
}
