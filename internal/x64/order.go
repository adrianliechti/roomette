package x64

import (
	"fmt"
	"os"
	"runtime"

	"github.com/adrianliechti/roomette/internal/host"
)

// An Ordering is how the memory accesses of x86-64 code that runs on
// several CPUs at once are ordered on an ARM64 host, whose processors keep
// fewer of them in order than x86-64 code may count on: on x86-64 no load
// or store passes a load before it, and no store passes a store before it
// (total store order), and on ARM64 any access may pass any other but for
// barriers, dependencies and the accesses that acquire or release. An
// x86-64 host keeps x86-64's order as it is.
type Ordering uint8

const (
	// OrderTSO keeps the order of every load and store, as x86-64 does:
	// a load of a general register acquires (LDAPR, or LDAR without
	// FEAT_LRCPC), a store releases (STLR), a load of a vector register
	// is followed by a barrier for loads (DMB ISHLD), a store of one
	// follows a barrier for stores (DMB ISHST), and a repeated MOVS or
	// STOS has a full barrier before and after. A load may pass a store
	// before it, of another place, as on x86-64.
	OrderTSO Ordering = iota
	// OrderScalar keeps the order of the loads and stores of general
	// registers and leaves those of vector registers and of repeated
	// string instructions unordered, as FEX-Emu does by default: a load
	// of a vector, such as memcpy's, may pass a load after it.
	OrderScalar
	// OrderRelaxed keeps no order but what LOCK-prefixed instructions,
	// XCHG, MFENCE, SFENCE and LFENCE ask for. Threads that share memory
	// otherwise, as a spin lock that a plain store releases does, may
	// see each other's stores in another order. It is there to measure
	// what the order costs.
	OrderRelaxed
	// OrderTurns has the CPUs take turns at x86-64 code: one runs it at a
	// time, and the turn orders everything.
	OrderTurns
)

// Order is what ROOMETTE_X64_ORDER asks for: tso, scalar, relaxed or
// turns. Unset it is tso.
var Order, orderOK = orderOf(os.Getenv("ROOMETTE_X64_ORDER"))

func orderOf(s string) (Ordering, bool) {
	switch s {
	case "", "tso":
		return OrderTSO, true
	case "scalar":
		return OrderScalar, true
	case "relaxed":
		return OrderRelaxed, true
	case "turns":
		return OrderTurns, true
	}
	return OrderTSO, false
}

// CheckOrder reports a ROOMETTE_X64_ORDER that names no ordering, which
// Order takes for tso.
func CheckOrder() error {
	if !orderOK {
		return fmt.Errorf("ROOMETTE_X64_ORDER=%s: the orderings are tso, scalar, relaxed and turns", os.Getenv("ROOMETTE_X64_ORDER"))
	}
	return nil
}

// TakesTurns reports whether x86-64 code takes turns among a guest's
// CPUs.
func TakesTurns() bool { return Order == OrderTurns }

// What a CPU among several that run x86-64 code at once orders, and how
// (Share): the code that the translator makes, and the interpreter's.
type ordering struct {
	// fences: LOCK-prefixed instructions and the fences are barriers, and
	// so is a LOCK CMPXCHG that fails.
	fences bool
	// scalar: the loads and stores of general registers acquire and
	// release; vector: those of vector registers and repeated strings are
	// fenced. Only on an ARM64 host.
	scalar, vector bool
	// steps: each instruction that the interpreter runs, and each time
	// that the kernel's code hands over to the guest's or back, is fenced
	// as a whole. Only on an ARM64 host.
	steps bool
}

// orderingOf is the ordering of a CPU: none on one CPU, nor where the
// CPUs take turns, and on an x86-64 host only the fences.
func orderingOf(shared bool, o Ordering) ordering {
	if !shared || o == OrderTurns {
		return ordering{}
	}
	if runtime.GOARCH != "arm64" {
		return ordering{fences: true}
	}
	return ordering{fences: true, scalar: o <= OrderScalar, vector: o == OrderTSO, steps: o <= OrderScalar}
}

// fence is host.Fence, where the CPU's ordering asks for it.
func (c *CPU) fence() {
	if c.order.steps {
		host.Fence()
	}
}
