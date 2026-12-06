//go:build arm64 || amd64

package a64

import "testing"

// TestAccessWraps loads from the end of the address space, which reaches
// round to page 0: translated code looks the page of the last byte up in
// the last entry of the table, which has to be empty to it.
func TestAccessWraps(t *testing.T) {
	p := newTiers(t)
	for _, inst := range []uint32{
		0xf9400020, // ldr x0, [x1]
		0x3dc00020, // ldr q0, [x1]
		0xf9000020, // str x0, [x1]
	} {
		for k := uint64(1); k < 8; k++ {
			p.load(inst, svc)
			p.run("wrap", func(m *machine) { m.setReg(1, -k) })
		}
	}
}
