package accel_test

import (
	"encoding/binary"
	"testing"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/mmu"
)

func TestTranslate(t *testing.T) {
	// Physical page zero starts one page into linear memory. Give each
	// level a nonzero index so a walk cannot skip or swap levels.
	const page = 4096
	const address = 1<<39 | 2<<30 | 3<<21 | 4<<12 | 0x123
	const readable = mmu.V | mmu.U | mmu.R | mmu.A
	space := accel.AddressSpace{PhysicalBase: page, PageTableRoot: page}
	ram := make([]byte, 7*page)
	write := func(table, index, target, flags int) {
		binary.LittleEndian.PutUint64(ram[(1+table)*page+index*8:], uint64(target<<10|flags))
	}
	for level := 1; level <= 3; level++ {
		write(level, level, level+1, mmu.V)
	}
	for _, test := range []struct {
		name   string
		flags  int
		access accel.Access
		want   bool
	}{
		{"read", readable, accel.Read, true},
		{"write", readable | mmu.W | mmu.D, accel.Write, true},
		{"execute", readable | mmu.X, accel.Execute, true},
		{"no execute", readable, accel.Execute, false},
		{"copy on write", readable | mmu.D, accel.Write, false},
		{"clean", readable | mmu.W, accel.Write, false},
		{"unaccessed", readable &^ mmu.A, accel.Read, false},
		{"kernel", readable &^ mmu.U, accel.Read, false},
		{"absent", readable &^ mmu.V, accel.Read, false},
		{"invalid access", readable, 3, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			write(4, 4, 5, test.flags)
			offset, ok := space.Translate(ram, address, test.access)
			if ok != test.want || ok && offset != 6*page+0x123 {
				t.Fatalf("offset %#x, allowed %t", offset, ok)
			}
		})
	}
	write(4, 4, 5, readable)
	for _, invalid := range []accel.AddressSpace{
		{PhysicalBase: page + 1, PageTableRoot: page},
		{PhysicalBase: page, PageTableRoot: page + 1},
		{PhysicalBase: page, PageTableRoot: ^uint64(page - 1)},
		{PhysicalBase: ^uint64(page - 1), PageTableRoot: page},
	} {
		if _, ok := invalid.Translate(ram, address, accel.Read); ok {
			t.Errorf("accepted invalid address space %+v", invalid)
		}
	}
	if _, ok := space.Translate(ram, address|1<<48, accel.Read); ok {
		t.Error("accepted an address beyond the user address space")
	}
	if _, ok := space.Translate(ram[:len(ram)-1], address, accel.Read); ok {
		t.Error("mapped a partial page past the end of RAM")
	}
	write(2, 2, 3, readable)
	if _, ok := space.Translate(ram, address, accel.Read); ok {
		t.Error("accepted a large page in a non-leaf entry")
	}
}
