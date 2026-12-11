package vsock

import (
	"bytes"
	"testing"
)

// A sequenced stream reads one message at a time, and drops what of one
// does not fit in the buffer, also where messages wrap around the ring.
func TestSeqpacketMessages(t *testing.T) {
	c := newConn(nil, 1, 2, typeSeqpacket)
	c.mu.Lock()
	defer c.mu.Unlock()
	if n, taken := c.take(make([]byte, 8)); n != 0 || taken != 0 {
		t.Fatalf("an empty stream read %d of %d", n, taken)
	}
	message := func(i, size int) []byte { return bytes.Repeat([]byte{byte('a' + i%26)}, size) }
	// Messages of 7 KiB fill the ring of 16 KiB twice over, each read with
	// a buffer that is larger, as large or smaller.
	sizes := []int{100, 7 << 10, 1}
	for i := range 12 {
		m := message(i, 7<<10)
		// Each message comes in two packets, of which the second ends it.
		c.buf.write([][]byte{m[:3000]}, 3000)
		c.partial += 3000
		c.buf.write([][]byte{m[3000:]}, len(m)-3000)
		c.msgs, c.partial = append(c.msgs, c.partial+len(m)-3000), 0
		p := make([]byte, sizes[i%3]+i%2*(8<<10))
		n, taken := c.take(p)
		if taken != len(m) || n != min(len(p), len(m)) || !bytes.Equal(p[:n], m[:n]) {
			t.Fatalf("message %d into %d bytes: read %d of %d", i, len(p), n, taken)
		}
		if c.buf.n != 0 || len(c.msgs) != 0 {
			t.Fatalf("message %d left %d bytes and %d messages", i, c.buf.n, len(c.msgs))
		}
	}
	// Two messages wait: each read takes one.
	for i := range 2 {
		c.buf.write([][]byte{message(i, 10)}, 10)
		c.msgs = append(c.msgs, 10)
	}
	for i := range 2 {
		p := make([]byte, 64)
		if n, _ := c.take(p); n != 10 || p[0] != byte('a'+i) {
			t.Fatalf("read %d: %q", i, p[:n])
		}
	}
}
