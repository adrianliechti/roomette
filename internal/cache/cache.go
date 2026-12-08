// Package cache keeps machine code that Roomette made in a directory, for
// the processes that run after: a later one takes it from there instead of
// making it again, as Rosetta 2 keeps what it translated.
//
// An entry is a file, named by a hash of its kind, its key and the program
// that made it. The program is the build ID of the running executable,
// which changes with any change to its code or to how it was built, so
// that one build never takes what another made. The file has a header with
// a checksum of the rest, and an entry whose header or checksum is wrong is
// no entry. Files are written under a temporary name and renamed into
// place, so that processes that share the directory see whole entries or
// none, and none waits for another.
//
// The directory keeps up to so many bytes. Every entry that a process
// takes counts as used then (its modification time), and where there are
// more bytes than that, those used longest ago go first. Prune does that,
// and Store from time to time. They also remove the directories of other
// layouts than this one, and partial files that a process left behind.
//
// Code from the directory runs in the process: whoever can write to the
// directory can run code there. Open makes it for the user alone, and
// refuses one that is someone else's or that others can write to; an
// entry must be the user's and writable by no one else. That is no
// defence against the user's own programs, which could as well change the
// executable itself.
package cache

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// layout names the directory of this version of the layout. Prune
	// removes those of the others.
	layout = "v1"
	// tagName marks the directory as a cache, for backup programs
	// (bford.info/cachedir), and as Roomette's: Prune and Clear remove
	// nothing from a directory without it.
	tagName = "CACHEDIR.TAG"
	tag     = "Signature: 8a477f597d28d172789f06886806bc55\n" +
		"# This file is a cache directory tag created by Roomette.\n" +
		"# For information about cache directory tags see https://bford.info/cachedir/\n"

	// A file that is being written has this prefix, and is left over if
	// it is older than partialAge.
	partial    = ".tmp-"
	partialAge = 10 * time.Minute

	// The header of an entry: magic, the checksum (CRC-32C) and the
	// length of the data, and the name of the entry.
	magic      = "roomette"
	headerSize = 8 + 4 + 4 + 8 + sha256.Size

	// MaxEntry is the most data an entry may have.
	MaxEntry = 1 << 30
)

// DefaultMax is how many bytes a directory keeps unless it is told
// otherwise.
const DefaultMax = 2 << 30 // 2 GiB

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// A Dir is a cache directory, open for its entries.
type Dir struct {
	root    string
	path    string // root/layout
	max     int64
	program string

	mu sync.Mutex
	// +checklocks:mu
	written int64 // bytes stored since the directory was last pruned
	// +checklocks:mu
	pruned bool
}

// Open opens the cache directory root, and makes it if there is none. It
// keeps up to max bytes there, or DefaultMax if max is 0. Open fails if the
// running executable has no build ID, or if the directory is not the
// user's alone.
func Open(root string, max int64) (*Dir, error) {
	if max <= 0 {
		max = DefaultMax
	}
	program := Program()
	if program == "" {
		return nil, errors.New("cache: the executable has no build ID")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	if err := private(root); err != nil {
		return nil, err
	}
	path := filepath.Join(root, layout)
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	if err := private(path); err != nil {
		return nil, err
	}
	if !tagged(root) {
		if err := writeFile(root, tagName, []byte(tag)); err != nil {
			return nil, err
		}
	}
	return &Dir{root: root, path: path, max: max, program: program}, nil
}

// Root is the directory.
func (d *Dir) Root() string { return d.root }

// name is the name of the entry of kind and key: a hash of them and of the
// program.
func (d *Dir) name(kind string, key []byte) [sha256.Size]byte {
	h := sha256.New()
	for _, s := range []string{"roomette cache", layout, d.program, kind} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	h.Write(key)
	return [sha256.Size]byte(h.Sum(nil))
}

// Load returns the data of the entry of kind and key, or nil if there is
// none or it is not whole. An entry that is not whole is removed.
func (d *Dir) Load(kind string, key []byte) []byte {
	name := d.name(kind, key)
	path := filepath.Join(d.path, kind, hex.EncodeToString(name[:]))
	b, err := readEntry(path)
	if errors.Is(err, errNoEntry) {
		os.Remove(path)
	}
	if err != nil {
		return nil
	}
	data, ok := check(b, name)
	if !ok {
		os.Remove(path)
		return nil
	}
	// Used now, which keeps it from the least recently used.
	now := time.Now()
	os.Chtimes(path, now, now)
	return data
}

var errNoEntry = errors.New("cache: no entry")

// readEntry reads a file of the directory, if it is one that the user
// alone can have written. Its error is errNoEntry for a file that cannot
// be an entry, or that others can write to.
func readEntry(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < headerSize || info.Size() > headerSize+MaxEntry || owned(info) != nil {
		return nil, errNoEntry
	}
	b := make([]byte, info.Size())
	if _, err := io.ReadFull(f, b); err != nil {
		return nil, err
	}
	return b, nil
}

// header is the header of an entry of data.
func header(name [sha256.Size]byte, data [][]byte) []byte {
	var sum uint32
	var n uint64
	for _, p := range data {
		sum = crc32.Update(sum, castagnoli, p)
		n += uint64(len(p))
	}
	h := make([]byte, 0, headerSize)
	h = append(h, magic...)
	h = binary.LittleEndian.AppendUint32(h, sum)
	h = binary.LittleEndian.AppendUint32(h, 0)
	h = binary.LittleEndian.AppendUint64(h, n)
	return append(h, name[:]...)
}

// check returns the data of entry b, if b is the whole entry of name.
func check(b []byte, name [sha256.Size]byte) ([]byte, bool) {
	if len(b) < headerSize || string(b[:8]) != magic || string(b[24:headerSize]) != string(name[:]) {
		return nil, false
	}
	data := b[headerSize:]
	if binary.LittleEndian.Uint64(b[16:]) != uint64(len(data)) || binary.LittleEndian.Uint32(b[12:]) != 0 ||
		crc32.Checksum(data, castagnoli) != binary.LittleEndian.Uint32(b[8:]) {
		return nil, false
	}
	return data, true
}

// Store makes data, its parts one after the other, the entry of kind and
// key. Whoever loads it before Store returns finds the entry as it was.
func (d *Dir) Store(kind string, key []byte, data ...[]byte) error {
	n := 0
	for _, p := range data {
		n += len(p)
	}
	if n > MaxEntry {
		return errors.New("cache: an entry too large")
	}
	name := d.name(kind, key)
	// Clear may have removed the directories.
	dir := filepath.Join(d.path, kind)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := writeFile(dir, hex.EncodeToString(name[:]), append([][]byte{header(name, data)}, data...)...); err != nil {
		return err
	}
	d.mu.Lock()
	d.written += int64(headerSize + n)
	prune := !d.pruned || d.written > d.max/16
	if prune {
		d.pruned, d.written = true, 0
	}
	d.mu.Unlock()
	if prune {
		return Prune(d.root, d.max)
	}
	return nil
}

// writeFile writes the file name of dir with the parts of data: under
// another name first, which it then renames to name. The file is the
// user's alone.
func writeFile(dir, name string, data ...[]byte) error {
	f, err := os.CreateTemp(dir, partial+"*")
	if err != nil {
		return err
	}
	for _, p := range data {
		if err == nil {
			_, err = f.Write(p)
		}
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, name))
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// tagged says whether root has Roomette's tag.
func tagged(root string) bool {
	b, err := os.ReadFile(filepath.Join(root, tagName))
	return err == nil && string(b) == tag
}

// isLayout says whether name is that of a layout's directory: v and a
// number.
func isLayout(name string) bool {
	return len(name) > 1 && name[0] == 'v' && strings.Trim(name[1:], "0123456789") == ""
}

// isEntry says whether name is that of an entry.
func isEntry(name string) bool {
	_, err := hex.DecodeString(name)
	return len(name) == 2*sha256.Size && err == nil && strings.ToLower(name) == name
}

// A file is an entry, or a partial one, as Prune finds it.
type file struct {
	path string
	size int64
	used time.Time
}

// files lists the entries of the layout's directory, and the partial files
// there.
func files(root string) (entries, partials []file, err error) {
	path := filepath.Join(root, layout)
	kinds, err := os.ReadDir(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, k := range kinds {
		if !k.IsDir() {
			continue
		}
		dir := filepath.Join(path, k.Name())
		list, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range list {
			isPartial := strings.HasPrefix(e.Name(), partial)
			if !e.Type().IsRegular() || !isPartial && !isEntry(e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			f := file{filepath.Join(dir, e.Name()), info.Size(), info.ModTime()}
			if isPartial {
				partials = append(partials, f)
			} else {
				entries = append(entries, f)
			}
		}
	}
	return entries, partials, nil
}

// Prune keeps the cache directory root to max bytes: it removes the
// entries that were used longest ago until no more are left. It also
// removes the directories of other layouts, and partial files that are
// older than a process takes to write one. It removes nothing from a
// directory without Roomette's tag, which Open writes.
func Prune(root string, max int64) error {
	if !tagged(root) {
		return nil
	}
	if list, err := os.ReadDir(root); err == nil {
		for _, e := range list {
			if e.IsDir() && isLayout(e.Name()) && e.Name() != layout {
				os.RemoveAll(filepath.Join(root, e.Name()))
			}
		}
	}
	entries, partials, err := files(root)
	if err != nil {
		return err
	}
	for _, p := range partials {
		if time.Since(p.used) > partialAge {
			os.Remove(p.path)
		}
	}
	var total int64
	for _, e := range entries {
		total += e.size
	}
	slices.SortFunc(entries, func(a, b file) int { return a.used.Compare(b.used) })
	for _, e := range entries {
		if total <= max {
			break
		}
		if err := os.Remove(e.path); err == nil || errors.Is(err, fs.ErrNotExist) {
			total -= e.size
		}
	}
	return nil
}

// Clear removes every entry and partial file from the cache directory
// root, of every layout. Like Prune, it removes nothing from a directory
// without Roomette's tag.
func Clear(root string) error {
	if !tagged(root) {
		return nil
	}
	list, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range list {
		if e.IsDir() && isLayout(e.Name()) {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Size is how many bytes the entries of the cache directory root have, and
// its partial files.
func Size(root string) (int64, error) {
	entries, partials, err := files(root)
	var n int64
	for _, f := range append(entries, partials...) {
		n += f.size
	}
	return n, err
}
