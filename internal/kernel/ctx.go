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
	ctxArgs             // 8 general and 8 floating-point arguments, the result in the first
	ctxGlobals   = ctxArgs + 16
)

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
