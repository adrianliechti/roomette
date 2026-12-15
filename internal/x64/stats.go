package x64

import "time"

// Stats counts what the engine did.
type Stats struct {
	Blocks, Insts, Bytes uint64 // translated
	Untranslated         uint64 // blocks whose first instruction is the interpreter's
	Enters               uint64
	Syscalls             uint64 // SYSCALLs that the engine ran, at a block's exit (exitDesc.syscall)
	Native               uint64 // runs of the kernel's compiled code's that needed no Go (CPU.Native)
	Misses, Fills        uint64
	Links, Unlinks       uint64
	Resets, Drops        uint64
	Loosened, Changed    uint64
	Once                 uint64 // blocks that ran after a look at a page which others stored into
	Finds, Compares      uint64
	Flushes, FullFlushes uint64
	Switches, Kept       uint64            // switches to another address space, and of them those to one whose entries were kept
	Trims                uint64            // times the tables' memory went back to the host (CPU.Trim)
	Turns                uint64            // accesses left to the interpreter because two pages took turns at one place of the table
	Straddles            uint64            // accesses that reach into two pages, left to the interpreter but for Spans
	Spans                uint64            // of those, the ones that the engine made itself (span)
	Strays               uint64            // blocks made again without groups, because an access of one looked for itself
	Why                  [4]uint64         // returns to the interpreter: not translated, budget, inside a block, an access
	Steps                map[string]uint64 // instructions left to the interpreter, by name
	Code, Translating    time.Duration
}
