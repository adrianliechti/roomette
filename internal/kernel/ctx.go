//go:build arm64 || amd64

package kernel

// What compiled code reaches through its context register: a block of
// 64-bit words. These are their indexes.
const (
	ctxGoSP      = iota // the host's stack pointer while compiled code runs
	ctxGoLR             // and where it continues (AArch64)
	ctxSP               // the compiled code's stack pointer while the host runs
	ctxLimit            // the lowest address its stack may reach
	ctxMem              // the address of the memory
	ctxMemBytes         // its size
	ctxMemPages         // and in pages
	ctxMemMask          // the bits of a 64-bit address that count
	ctxExit             // why compiled code left: exit*
	ctxExitArg          // which import or hook, or which trap; a hook's answer
	ctxTarget           // the function a task starts with
	ctxTable            // the address of the table
	ctxTableLen         // and its length
	ctxFaultAddr        // where a memory fault of the code was (fault.go)
	ctxFaultPC          // and the code's address that made it
	ctxCopied           // where the source of the last memory.copy of half a page or more began (AArch64)
	ctxSeats            // the address of the seats of waiting tasks, or 0 where only the host switches (seats.go)
	ctxTask             // and which task runs
	ctxArgs             // 8 general and 8 floating-point arguments, the result in the first
	ctxGlobals   = ctxArgs + 16
	// The globals follow, and after them two words for each imported
	// function: the address of its native code, and what X8 has for it
	// (nativeSlots).
)

// nativeSlots says, for each imported function, the index in the context
// of its two words of native code (Instance.SetNative), or -1 for one that
// has none: one whose arguments and result are not all integers, or where
// the compiled code has no way to call native code (nativeImports).
func nativeSlots(m *Module) []int32 {
	slots := make([]int32, m.ImportedFuncs)
	base := ctxGlobals + len(m.Globals)
	for i := range slots {
		slots[i] = -1
		ft := m.Types[m.Funcs[i]]
		ints := len(ft.Params) <= nativeArgs && len(ft.Results) <= 1
		for _, t := range append(ft.Params, ft.Results...) {
			ints = ints && (t == I32 || t == I64)
		}
		// A context word that a load with an unsigned 12-bit offset of
		// eight bytes reaches.
		if nativeImports && ints && base+2*i+1 < 1<<12 {
			slots[i] = int32(base + 2*i)
		}
	}
	return slots
}

const (
	exitDone   = iota // the task's function returned
	exitImport        // an imported function is called
	exitHook          // a function with a hook was entered
	exitTrap          // the code cannot go on
)

// Why code cannot go on.
const (
	trapUnreachable = iota
	trapDivide
	trapOverflow
	trapTable
	trapStack
	trapMemory
	trapAtomic
	trapFault
)

var trapNames = [...]string{"unreachable executed", "integer divide by zero", "integer overflow", "indirect call of nothing, or of another type", "stack exhausted", "memory access out of bounds",
	"wait or notification at an address that is not aligned or not in the memory", "memory fault"}
