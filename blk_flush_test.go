//go:build amd64 || arm64

package roomette

import (
	"bytes"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

// A flush on a CPU can run while a worker zeroes or discards a block. The
// next flush, after the request completes, must persist the new map.
func TestDiskZeroDuringFlush(t *testing.T) {
	t.Run("partial", func(t *testing.T) { checkZeroDuringFlush(t, blkWriteZeroes, 512, 512) })
	t.Run("discard", func(t *testing.T) { checkZeroDuringFlush(t, blkDiscard, 0, overlayBlock) })
}

func checkZeroDuringFlush(t *testing.T, op uint32, off, length int64) {
	const size = 8192
	_, base := testImage(t, size, 112)
	delta := tempFile(t)
	o, err := NewOverlay(delta, base, size)
	if err != nil {
		t.Fatal(err)
	}
	d := &disk{Disk: Disk{Overlay: o, Size: size, Sync: SyncNone}}
	synctest.Test(t, func(t *testing.T) {
		o.copying.lock(0, 0)
		done := make(chan uint8, 1)
		go func() {
			done <- d.serve(&blkRequest{op: op, off: off, length: length})
		}()
		synctest.Wait() // zeroes wait for the first block
		first := d.serve(&blkRequest{op: blkFlush})
		o.copying.unlock(0, 0)
		if zero := <-done; first != blkOK || zero != blkOK {
			t.Fatalf("flush returned %d and operation %d returned %d", first, op, zero)
		}
	})
	if status := d.serve(&blkRequest{op: blkFlush}); status != blkOK {
		t.Fatalf("flush after operation %d returned %d", op, status)
	}
	reopened, err := OpenOverlay(delta, base)
	if err != nil {
		t.Fatal(err)
	}
	want := contents(t, base.Image, size)
	if op != blkDiscard || !o.noPunch.Load() {
		clear(want[off : off+length])
	}
	if !bytes.Equal(contents(t, reopened, size), want) {
		t.Fatal("lost flushed zeroes after reopening the disk")
	}
}

// Two queues can issue a flush together. The second must not treat
// the first one's pending writes as durable before the flush finishes.
func TestDiskConcurrentFlush(t *testing.T) {
	const size = 8192
	_, base := testImage(t, size, 113)
	delta := tempFile(t)
	o, err := NewOverlay(delta, base, size)
	if err != nil {
		t.Fatal(err)
	}
	d := &disk{Disk: Disk{Overlay: o, Size: size, Sync: SyncNone}}
	d.unsynced.Store(true)
	o.flushing.Lock()
	done := make(chan uint8, 2)
	flush := func() { done <- d.serve(&blkRequest{op: blkFlush}) }
	go flush()
	deadline := time.Now().Add(time.Second)
	for d.unsynced.Load() {
		if time.Now().After(deadline) {
			o.flushing.Unlock()
			t.Fatal("the first flush did not start")
		}
		runtime.Gosched()
	}
	started := make(chan struct{})
	go func() {
		close(started)
		flush()
	}()
	<-started
	select {
	case result := <-done:
		o.flushing.Unlock()
		<-done
		t.Fatalf("a flush returned %d with the previous flush blocked", result)
	case <-time.After(10 * time.Millisecond):
	}
	o.flushing.Unlock()
	for range 2 {
		if status := <-done; status != blkOK {
			t.Fatalf("flush returned %d", status)
		}
	}
}

// A failed flush leaves all pending writes for the next attempt.
func TestDiskFailedFlush(t *testing.T) {
	const size = 512
	f := tempDisk(t, make([]byte, size))
	b := newBlkTest(t, Disk{File: f, Size: size, Sync: SyncFull})
	if _, status := b.do(blkOut, 0, bytes.Repeat([]byte{1}, size)); status != blkOK {
		t.Fatalf("write returned %d", status)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		if _, status := b.do(blkFlush, 0, nil); status != blkIOError {
			t.Fatalf("flush %d returned %d, want I/O error", i, status)
		}
	}
}
