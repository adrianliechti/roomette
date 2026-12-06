//go:build arm64 || amd64

package roomette

import (
	"bytes"
	"encoding/binary"
	"testing"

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
