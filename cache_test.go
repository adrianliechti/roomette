package roomette

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/kernel"
)

// The tests' guests share a cache of their own, which goes when they end,
// unless ROOMETTE_CACHE names one.
func TestMain(m *testing.M) {
	if os.Getenv("ROOMETTE_CACHE") != "" {
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "roomette-cache-")
	if err == nil {
		os.Setenv("ROOMETTE_CACHE", dir)
	}
	code := m.Run()
	if err == nil {
		os.RemoveAll(dir)
	}
	os.Exit(code)
}

func TestDefaultCache(t *testing.T) {
	t.Setenv("ROOMETTE_CACHE", "0")
	if dir := DefaultCache().Dir(); dir != "" {
		t.Errorf("ROOMETTE_CACHE=0: %q", dir)
	}
	t.Setenv("ROOMETTE_CACHE", "/somewhere")
	if dir := DefaultCache().Dir(); dir != "/somewhere" {
		t.Errorf("ROOMETTE_CACHE=/somewhere: %q", dir)
	}
	t.Setenv("ROOMETTE_CACHE", "")
	if user, err := os.UserCacheDir(); err == nil {
		if dir := DefaultCache().Dir(); dir != filepath.Join(user, "roomette", "code") {
			t.Errorf("without ROOMETTE_CACHE: %q", dir)
		}
	}
	none := NewCache("", 0)
	if n, err := none.Size(); n != 0 || err != nil || none.Prune(0) != nil || none.Clear() != nil {
		t.Error("a cache without a directory")
	}
	missing := NewCache(filepath.Join(t.TempDir(), "none"), 0)
	if n, err := missing.Size(); n != 0 || err != nil || missing.Prune(0) != nil || missing.Clear() != nil {
		t.Errorf("a cache whose directory is not there: %d, %v", n, err)
	}
}

// Run keeps the kernel's code in the cache and takes it from there: a
// second boot uses the entry that the first made, as do two guests at once,
// whose code is then at two addresses; a damaged entry is compiled again,
// and a guest with several CPUs has code of its own.
func TestKernelCodeCache(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	dir := t.TempDir()
	cache := NewCache(dir, 0)
	boot := func(c *Cache, cpus int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, Console: &console, Cache: c, CPUs: cpus, InitFiles: map[string][]byte{
			"init": []byte("#!/bin/busybox sh\necho CACHED-GUEST\nexec /bin/busybox poweroff -f\n"),
		}})
		if err != nil || !strings.Contains(console.String(), "CACHED-GUEST") {
			t.Errorf("boot: %v\n%s", err, console.String())
		}
	}
	entries := func() []string {
		t.Helper()
		list, _ := filepath.Glob(filepath.Join(dir, "v1", "kernel", "*"))
		return list
	}

	boot(cache, 1)
	list := entries()
	if len(list) != 1 {
		t.Fatalf("%d entries after a boot", len(list))
	}
	entry := list[0]
	used := func() time.Time {
		info, err := os.Stat(entry)
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime()
	}
	past := time.Now().Add(-time.Hour)
	os.Chtimes(entry, past, past)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { boot(cache, 1) })
	}
	wg.Wait()
	if !used().After(past) || len(entries()) != 1 {
		t.Fatalf("the entry was not used: %v, %d entries", used(), len(entries()))
	}

	damaged, err := os.ReadFile(entry)
	if err != nil {
		t.Fatal(err)
	}
	damaged[len(damaged)/2] ^= 1
	os.WriteFile(entry, damaged, 0o600)
	boot(cache, 1)
	if b, err := os.ReadFile(entry); err != nil || bytes.Equal(b, damaged) {
		t.Fatalf("the damaged entry is still there: %v", err)
	}

	boot(cache, 2)
	if n := len(entries()); n != 2 {
		t.Errorf("%d entries after a boot with two CPUs", n)
	}
	if n, err := cache.Size(); err != nil || n < 10<<20 {
		t.Errorf("Size: %d bytes, %v", n, err)
	}
	if err := cache.Prune(0); err != nil || len(entries()) != 0 {
		t.Errorf("Prune(0): %v, %d entries", err, len(entries()))
	}
	boot(cache, 1)
	if err := cache.Clear(); err != nil || len(entries()) != 0 {
		t.Errorf("Clear: %v, %d entries", err, len(entries()))
	}

	// A cache without a directory keeps nothing.
	boot(NewCache("", 0), 1)
	if len(entries()) != 0 {
		t.Error("a cache without a directory kept code")
	}
}

// bundle/roomette.sum has the sums of the bundle as it is, which Run takes
// for Bundle and Bundle32 themselves, not for copies of them nor for
// kernels of other sizes.
func TestBundleSum(t *testing.T) {
	for _, b := range [][]byte{Bundle, Bundle32} {
		sum, ok := bundleSum(bundleSums, b)
		if !ok {
			t.Skip("bundle/roomette.sum is not of this bundle, which Run hashes when it starts then: go generate . writes it")
		}
		if sum != kernel.Sum(b) {
			t.Error("bundle/roomette.sum is out of date: go generate . writes it")
		}
		if _, ok := bundleSum(bundleSums, bytes.Clone(b)); ok {
			t.Error("a copy of the bundle has its sum")
		}
		if _, ok := bundleSum(strings.ReplaceAll(bundleSums, " "+strconv.Itoa(len(b))+" ", " 1 "), b); ok {
			t.Error("the sum of a bundle of another size")
		}
		if _, ok := bundleSum("", b); ok {
			t.Error("a sum without a line for the bundle")
		}
	}
	if _, ok := bundleSum(bundleSums, nil); ok {
		t.Error("a sum for no kernel")
	}
}
