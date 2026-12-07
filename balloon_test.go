//go:build arm64 || amd64

package roomette

import (
	"bytes"
	"context"
	"encoding/binary"
	"runtime"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/virtio/virtiotest"
)

// pfns is the le32 page numbers that a driver sends for pages first to
// first+n.
func pfns(first, n uint32) []byte {
	b := make([]byte, 4*n)
	for i := range n {
		binary.LittleEndian.PutUint32(b[4*i:], first+i)
	}
	return b
}

// balloonConfig is what the driver reads of the configuration: the pages
// that the host asks for, and those that the guest gave.
func balloonConfig(d *virtiotest.Driver) (target, given uint32) {
	c := d.Config(0, 8)
	return binary.LittleEndian.Uint32(c), binary.LittleEndian.Uint32(c[4:])
}

// The host asks for pages through the configuration, and the driver gives
// and takes them back on the inflating and deflating queues.
func TestBalloonInflates(t *testing.T) {
	var bal Balloon
	d := virtiotest.New(t, &bal.dev, 1<<20)
	bal.dev.mem = d.Mem
	if want := uint64(balloonDeflateOnOOM | balloonReporting); d.Features&0xffffff != want {
		t.Fatalf("features %#x, want %#x", d.Features, want)
	}

	generation := d.Generation()
	bal.Ask(64 << 10)
	select {
	case <-d.Woken:
	default:
		t.Fatal("asking did not wake a CPU")
	}
	if !d.Poll() {
		t.Fatal("a change of the configuration did not interrupt")
	}
	if status := d.Interrupt(); status&2 == 0 {
		t.Fatalf("interrupt status %#x, want the configuration's bit", status)
	}
	if got := d.Generation(); got == generation {
		t.Fatal("the configuration's generation did not change")
	}
	if target, given := balloonConfig(d); target != 16 || given != 0 {
		t.Fatalf("config target %d given %d, want 16 and 0", target, given)
	}

	// The guest gives pages 100 to 115, which it wrote to before.
	pages := d.Mem[100*balloonPage : 116*balloonPage]
	for i := range pages {
		pages[i] = 0xa5
	}
	d.Add(balloonInflate, [][]byte{pfns(100, 16)})
	if !d.Kick(balloonInflate) {
		t.Fatal("inflating did not interrupt")
	}
	if used := d.Used(balloonInflate); len(used) != 1 {
		t.Fatalf("%d chains returned, want 1", len(used))
	}
	if got := bal.Given(); got != 64<<10 {
		t.Fatalf("given %d, want %d", got, 64<<10)
	}
	if _, given := balloonConfig(d); given != 16 {
		t.Fatalf("config given %d, want 16", given)
	}
	// On Linux, the host's system has the pages back, and they are zero
	// to the guest when it uses them again.
	if runtime.GOOS == "linux" && !bytes.Equal(pages, make([]byte, len(pages))) {
		t.Error("the pages that the guest gave still have what it wrote")
	}

	// It takes 8 back, and asks for no more.
	d.Add(balloonDeflate, [][]byte{pfns(100, 8)})
	d.Kick(balloonDeflate)
	d.Used(balloonDeflate)
	if got := bal.Given(); got != 32<<10 {
		t.Fatalf("given %d after deflating, want %d", got, 32<<10)
	}
	// Page numbers beyond the memory are not the host's to give back.
	d.Add(balloonInflate, [][]byte{pfns(1<<20, 4)})
	d.Kick(balloonInflate)
	if got := bal.Given(); got != 48<<10 {
		t.Fatalf("given %d, want %d", got, 48<<10)
	}
	// Nor is the last number there is, after which there is none.
	d.Add(balloonInflate, [][]byte{pfns(1<<32-2, 2)})
	d.Kick(balloonInflate)
	if got := bal.Given(); got != 56<<10 {
		t.Fatalf("given %d, want %d", got, 56<<10)
	}
}

// A report is the free memory itself, which comes back to the guest with
// the chain.
func TestBalloonReports(t *testing.T) {
	var bal Balloon
	d := virtiotest.New(t, &bal.dev, 1<<20)
	bal.dev.mem = d.Mem
	r := d.Add(balloonReports, nil, 3*balloonPage)
	for i := range r.In[0] {
		r.In[0][i] = 1
	}
	if !d.Kick(balloonReports) {
		t.Fatal("a report did not interrupt")
	}
	if used := d.Used(balloonReports); len(used) != 1 || used[0].Head != r.Head {
		t.Fatalf("returned %v, want the report", used)
	}
	if bal.Given() != 0 {
		t.Fatal("reported memory counts as given")
	}
}

// Reclaim asks for everything until the guest gives no more, then lets it
// have its memory again.
func TestBalloonReclaim(t *testing.T) {
	var bal Balloon
	if _, err := bal.Reclaim(t.Context()); err == nil {
		t.Fatal("Reclaim without a driver did not fail")
	}
	d := virtiotest.New(t, &bal.dev, 1<<20)
	bal.dev.mem = d.Mem

	// The driver gives what is asked as far as its 64 pages from page 128
	// go, 16 at a time, and takes them back as the host asks for less.
	done := make(chan struct{})
	driven := make(chan struct{})
	go func() {
		defer close(driven)
		var held uint32
		for {
			select {
			case <-done:
				return
			case <-d.Woken:
			case <-time.After(5 * time.Millisecond):
			}
			d.Poll()
			d.Interrupt()
			target, _ := balloonConfig(d)
			switch {
			case target > held && held < 64:
				n := min(16, target-held, 64-held)
				d.Add(balloonInflate, [][]byte{pfns(128+held, n)})
				d.Kick(balloonInflate)
				d.Used(balloonInflate)
				held += n
			case target < held:
				n := held - target
				d.Add(balloonDeflate, [][]byte{pfns(128+target, n)})
				d.Kick(balloonDeflate)
				d.Used(balloonDeflate)
				held = target
			}
		}
	}()
	defer func() { close(done); <-driven }()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got, err := bal.Reclaim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got != 64*balloonPage {
		t.Fatalf("Reclaim got %d bytes, want %d", got, 64*balloonPage)
	}
	for deadline := time.Now().Add(5 * time.Second); bal.Given() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the guest kept %d bytes after Reclaim", bal.Given())
		}
	}
}

// The entropy device fills each buffer that the driver has for it.
func TestEntropy(t *testing.T) {
	d := virtiotest.New(t, &entropy{}, 1<<20)
	r := d.Add(0, nil, 64, 100)
	if !d.Kick(0) {
		t.Fatal("entropy did not interrupt")
	}
	used := d.Used(0)
	if len(used) != 1 || used[0].Head != r.Head || used[0].Len != 164 {
		t.Fatalf("returned %v, want 164 bytes of chain %d", used, r.Head)
	}
	for _, b := range r.In {
		if bytes.Equal(b, make([]byte, len(b))) {
			t.Fatal("a buffer is still zero")
		}
	}
}
