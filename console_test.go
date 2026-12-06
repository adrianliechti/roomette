//go:build arm64 || amd64

package roomette

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/virtio/virtiotest"
)

// What the guest writes to its console reaches Config.Console, in order,
// whatever the buffers that it comes in.
func TestConsole(t *testing.T) {
	var got bytes.Buffer
	d := virtiotest.New(t, &console{out: &consoleOut{w: &got}}, 1<<20)
	if d.Features&consoleSize == 0 {
		t.Fatal("the console does not offer its size")
	}
	if config := d.Config(0, 4); binary.LittleEndian.Uint16(config) != consoleColumns || binary.LittleEndian.Uint16(config[2:]) != consoleRows {
		t.Fatalf("configuration % x", config)
	}
	input := d.Add(consoleReceive, nil, 4096)
	d.Kick(consoleReceive)
	first := d.Add(consoleTransmit, [][]byte{[]byte("hello, ")})
	second := d.Add(consoleTransmit, [][]byte{[]byte("wor"), []byte("ld\n")})
	d.Kick(consoleTransmit)
	used := d.Used(consoleTransmit)
	if len(used) != 2 || used[0].Head != first.Head || used[1].Head != second.Head || used[0].Len != 0 || used[1].Len != 0 {
		t.Fatalf("the written buffers came back as %v", used)
	}
	if got.String() != "hello, world\n" {
		t.Fatalf("the console has %q", got.String())
	}
	// No input: the buffer for it stays with the device.
	if used := d.Used(consoleReceive); len(used) != 0 || input == nil {
		t.Fatalf("input came back: %v", used)
	}
}

// Without Config.Console, what the guest writes goes nowhere.
func TestConsoleWithoutWriter(t *testing.T) {
	d := virtiotest.New(t, &console{out: &consoleOut{}}, 1<<20)
	sent := d.Add(consoleTransmit, [][]byte{[]byte("nowhere\n")})
	d.Kick(consoleTransmit)
	if used := d.Used(consoleTransmit); len(used) != 1 || used[0].Head != sent.Head {
		t.Fatalf("the written buffer came back as %v", used)
	}
}

// What Config.ConsoleInput has goes to the buffers that the driver keeps
// ready, across several where one is too small, and waits for more where
// the driver has none.
func TestConsoleInput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	in := make(chan []byte, consoleBacklog)
	c := &console{out: &consoleOut{}, in: in}
	d := virtiotest.New(t, c, 1<<20)
	const text = "echo hello, guest\n"
	go readConsole(ctx, strings.NewReader(text), in, c.woken)
	c.begin()

	var got []byte
	read := func(buffers int) {
		t.Helper()
		var reqs []*virtiotest.Request
		for range buffers {
			reqs = append(reqs, d.Add(consoleReceive, nil, 8))
		}
		d.Kick(consoleReceive)
		byHead := map[uint16]*virtiotest.Request{}
		for _, r := range reqs {
			byHead[r.Head] = r
		}
		for deadline := time.Now().Add(2 * time.Second); len(byHead) > 0 && time.Now().Before(deadline); {
			for _, u := range d.Used(consoleReceive) {
				got = append(got, byHead[u.Head].In[0][:u.Len]...)
				delete(byHead, u.Head)
			}
			select {
			case <-d.Woken:
				d.Poll()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	// Two buffers of 8 bytes take 16 of the 18; the rest waits for the
	// driver's next buffer.
	read(2)
	if string(got) != text[:16] {
		t.Fatalf("the guest has %q", got)
	}
	read(1)
	if string(got) != text {
		t.Fatalf("the guest has %q", got)
	}
}

// A guest reads from its console what the host has for it, also what the
// host had before the guest's console was there.
func TestGuestConsoleInput(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	for _, cpus := range []int{1, 4} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		var out bytes.Buffer
		init := "#!/bin/busybox sh\nread line\necho \"guest read: $line\"\nexec /bin/busybox poweroff -f\n"
		err := Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Console: &out, ConsoleInput: strings.NewReader("hello from the host\n"),
			InitFiles: map[string][]byte{"init": []byte(init)}})
		cancel()
		if err != nil || !strings.Contains(out.String(), "guest read: hello from the host") {
			t.Fatalf("%d CPUs: %v\n%s", cpus, err, out.String())
		}
	}
}
