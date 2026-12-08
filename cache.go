package roomette

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/adrianliechti/roomette/internal/cache"
)

// A Cache is a directory where Run keeps the machine code that it compiles
// the kernel to, so that the next Run, in this process or in a later one,
// takes the code from there instead of compiling the kernel again. A file
// there is code that one build of the program made for one kernel, one
// kind of memory and one host processor, and no other build takes it.
// Several processes can use a cache at once.
//
// Whoever can write to the directory can run code in the processes that
// use it. Run uses a directory only if it belongs to the user and no one
// else can write to it, and makes it so when it makes one.
type Cache struct {
	dir string
	max int64
}

// DefaultCacheMax, 2 GiB, is how many bytes a cache keeps unless NewCache
// is told otherwise: when it holds more, what was used longest ago goes.
const DefaultCacheMax = cache.DefaultMax

// NewCache returns the cache in directory dir, which Run makes if there is
// none, and which keeps up to max bytes, or DefaultCacheMax if max is 0. With
// no directory, "", the cache keeps nothing.
func NewCache(dir string, max int64) *Cache {
	if max <= 0 {
		max = DefaultCacheMax
	}
	return &Cache{dir: dir, max: max}
}

// DefaultCache returns the cache of a Config without one: the directory that
// ROOMETTE_CACHE names, or roomette/code in the user's cache directory
// (os.UserCacheDir). ROOMETTE_CACHE=0 means none.
func DefaultCache() *Cache {
	dir := os.Getenv("ROOMETTE_CACHE")
	switch dir {
	case "0":
		dir = ""
	case "":
		if user, err := os.UserCacheDir(); err == nil {
			dir = filepath.Join(user, "roomette", "code")
		}
	}
	return NewCache(dir, 0)
}

// Dir is the cache's directory, or "" for a cache that keeps nothing.
func (c *Cache) Dir() string { return c.dir }

// Size is how many bytes the cache holds.
func (c *Cache) Size() (int64, error) {
	if c.dir == "" {
		return 0, nil
	}
	return cache.Size(c.dir)
}

// Prune leaves at most max bytes in the cache: it removes the code that was
// used longest ago first. It also removes what other versions of Roomette
// left there, and files that a process began to write but did not finish.
// Run prunes the cache to its own maximum from time to time.
func (c *Cache) Prune(max int64) error {
	if c.dir == "" {
		return nil
	}
	return cache.Prune(c.dir, max)
}

// Clear removes everything that Run kept in the cache. It leaves a
// directory that has no tag of Roomette's (CACHEDIR.TAG) alone, as Prune
// does.
func (c *Cache) Clear() error {
	if c.dir == "" {
		return nil
	}
	err := cache.Clear(c.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// open opens the cache for a Run, or returns nil if it keeps nothing or its
// directory cannot be used.
func (c *Cache) open() *codeCache {
	if c == nil || c.dir == "" {
		return nil
	}
	d, err := cache.Open(c.dir, c.max)
	if err != nil {
		return nil
	}
	return &codeCache{dir: d}
}

// A codeCache is the cache of one Run. It stores while the guest runs, and
// Run waits for that before it returns.
type codeCache struct {
	dir     *cache.Dir
	pending sync.WaitGroup
}

func (c *codeCache) kind(kind string) *cacheKind { return &cacheKind{c, kind} }

// wait waits until what the Run stores is stored.
func (c *codeCache) wait() {
	if c != nil {
		c.pending.Wait()
	}
}

// A cacheKind is the entries of one kind: the kernel's code is "kernel".
type cacheKind struct {
	c    *codeCache
	kind string
}

func (k *cacheKind) Load(key []byte) []byte { return k.c.dir.Load(k.kind, key) }

func (k *cacheKind) Store(key []byte, data ...[]byte) {
	k.c.pending.Go(func() { k.c.dir.Store(k.kind, key, data...) })
}

// bundleSum is the hash of kernel from sums (bundleSums), if kernel is
// Bundle or Bundle32 itself, not a copy, and sums has it for a file of its
// size. Otherwise Run hashes the kernel when it starts, as it does a
// bundle that was built by hand, without tools/bundlesum.
//
// The hash may be out of date if the bundle was built again with the same
// size, but the build ID of the executable, which the cache's names have
// too, changes with the bytes that it embeds: an executable finds only the
// code that it compiled from its own Bundle.
func bundleSum(sums string, kernel []byte) (sum [sha256.Size]byte, ok bool) {
	var name string
	for _, b := range []struct {
		name  string
		bytes []byte
	}{{"roomette.wasm", Bundle}, {"roomette32.wasm", Bundle32}} {
		if len(kernel) != 0 && len(kernel) == len(b.bytes) && &kernel[0] == &b.bytes[0] {
			name = b.name
		}
	}
	if name == "" {
		return sum, false
	}
	for line := range strings.Lines(sums) {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != name || f[1] != strconv.Itoa(len(kernel)) {
			continue
		}
		if h, err := hex.DecodeString(f[2]); err == nil && len(h) == len(sum) {
			return [sha256.Size]byte(h), true
		}
	}
	return sum, false
}
