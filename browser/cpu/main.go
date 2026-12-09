//go:build js && wasm

// Command cpu is the guest CPU of a guest in a web page: the AArch64 and
// x86-64 interpreters, compiled to WebAssembly. The page's worker runs the
// kernel and calls these for its cpu_* imports (see ../worker.js).
//
// The kernel's memory is a WebAssembly.Memory that this module cannot
// address, so the interpreters work on a copy (mmu.Mirror): each call
// fetches the pages it touches and writes back the ones it changed.
//
// AArch64 and x86-64 code is translated to WebAssembly besides (internal/wasm):
// the translated blocks use the kernel's memory itself, and cpu_run and
// cpu_x64_run call the translators' runtimes first and this module (miss,
// missX64) only for what those leave.
package main

import (
	"encoding/json"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"syscall/js"

	a64wasm "github.com/adrianliechti/roomette/internal/a64/wasm"
	"github.com/adrianliechti/roomette/internal/guest"
	"github.com/adrianliechti/roomette/internal/mmu"
	"github.com/adrianliechti/roomette/internal/wasm"
	x64wasm "github.com/adrianliechti/roomette/internal/x64/wasm"
)

type host struct {
	memory js.Value // the kernel's WebAssembly.Memory
	// The pager copies pages between the kernel's memory and its stage,
	// which this copies to and from ram: in JavaScript, because a value
	// of syscall/js has a finalizer, and a page made one each time.
	stage, get, put js.Value
	ram             []byte
	mirror          *mmu.Mirror
	cpu             *guest.CPU
	jit             *wasm.JS // AArch64
	x86             *wasm.JS
	isa             uint64 // the features the AArch64 blocks were made for, once set
	limit           uint64 // what the collector keeps this module's memory under
}

// A WebAssembly memory of 32-bit addresses ends at 4 GiB, and this module's
// is where the copy of the guest's memory is: one allocation that is most of
// the heap and never garbage. The collector, left alone, runs when the heap
// has grown by as much as was live after its last run — so with a copy of
// 2 GiB it would wait for 2 GiB of garbage, which the memory has no room
// for, and the module would run out of memory with nearly all of what it
// holds beside the copy free for the taking.
//
// heapLimit is what the collector is told to keep the module under instead:
// the copy and room beside it — for the translators' tables and the garbage
// between two runs — that grows with the guest, up to what the memory holds.
const (
	heapMost    = 4<<30 - 64<<20 // the memory's end, less what the runtime holds outside its heap
	heapRoomMin = 384 << 20
)

func heapLimit(guest uint64) uint64 {
	return min(guest+max(guest/4, heapRoomMin), heapMost)
}

// flushed forgets what the interpreters and the translators know of the
// mappings, if v is true: the worker flushed the runtimes since this module
// last ran.
func (h *host) flushed(v js.Value) {
	if !v.Truthy() {
		return
	}
	h.cpu.Flush(0, 0)
	for _, j := range h.jits() {
		j.Flushed()
	}
}

// jits are the translators there are.
func (h *host) jits() []*wasm.JS {
	var j []*wasm.JS
	for _, t := range []*wasm.JS{h.jit, h.x86} {
		if t != nil {
			j = append(j, t)
		}
	}
	return j
}

// pagerJS makes the pager of memory: get(p) copies page p to stage, and
// put(p) stage to page p.
const pagerJS = `let view = new Uint8Array(memory.buffer);
const stage = new Uint8Array(4096);
const mem = () => (view.byteLength ? view : (view = new Uint8Array(memory.buffer)));
return {
  stage,
  get(p) { stage.set(mem().subarray(p * 4096, p * 4096 + 4096)); },
  put(p) { mem().set(stage, p * 4096); },
};`

// fetch copies page p of the kernel's memory to ram.
func (h *host) fetch(p uint64) {
	h.get.Invoke(p)
	js.CopyBytesToGo(h.ram[p<<12:][:1<<12], h.stage)
}

// store copies page p of ram to the kernel's memory.
func (h *host) store(p uint64) {
	js.CopyBytesToJS(h.stage, h.ram[p<<12:][:1<<12])
	h.put.Invoke(p)
}

// call runs f on a copy of the kernel's memory that is current, and writes
// back the pages that it changed.
func (h *host) call(f func() any) any {
	h.mirror.Begin()
	v := f()
	for _, p := range h.mirror.Written {
		h.store(p)
	}
	return v
}

func u64(v js.Value) uint64 {
	if v.Type() == js.TypeString {
		n, _ := strconv.ParseUint(v.String(), 10, 64)
		return n
	}
	return uint64(v.Float())
}

func str(v uint64) string { return strconv.FormatUint(v, 10) }

func main() {
	h := &host{}
	fn := func(f func(args []js.Value) any) js.Func {
		return js.FuncOf(func(_ js.Value, args []js.Value) any { return h.call(func() any { return f(args) }) })
	}
	api := map[string]any{
		// attach(memory, jit) gives this the kernel's memory, before it
		// runs. With jit, it returns the translators' {run, runX64,
		// clear}, or null if the browser cannot run them: run(cpu, regs)
		// and runX64 for cpu_run and cpu_x64_run to call first, and clear
		// for cpu_clear. A jit of "timed" has the translators measure
		// their times for jitStats. The sixth argument, a function, is the
		// kernel's monotonic clock in nanoseconds, which the guest's
		// counter reads.
		"attach": js.FuncOf(func(_ js.Value, args []js.Value) any {
			h.memory = args[0]
			pager := js.Global().Get("Function").New("memory", pagerJS).Invoke(h.memory)
			h.stage, h.get, h.put = pager.Get("stage"), pager.Get("get"), pager.Get("put")
			size := uint64(h.memory.Get("buffer").Get("byteLength").Int())
			h.limit = heapLimit(size)
			debug.SetMemoryLimit(int64(h.limit))
			h.ram = make([]byte, size)
			h.mirror = mmu.NewMirror(size>>12, h.fetch)
			h.cpu = guest.New(h.ram, h.mirror)
			if len(args) > 5 && args[5].Type() == js.TypeFunction {
				monotonic := args[5]
				h.cpu.SetClock(func() uint64 { return uint64(monotonic.Invoke().Float()) })
			}
			if len(args) < 2 || !args[1].Truthy() {
				return nil
			}
			written := func(page []byte) {
				for _, j := range h.jits() {
					j.Written(page)
				}
			}
			ref := h.cpu.Interpreter()
			var err error
			if h.jit, err = wasm.NewJS(h.memory, h.ram, h.mirror.Touch, a64wasm.NewISA(ref, written)); err == nil {
				h.x86, err = wasm.NewJS(h.memory, h.ram, h.mirror.Touch, x64wasm.NewISA(h.cpu.X86(), h.mirror.Touch))
			}
			if err != nil {
				js.Global().Get("console").Call("warn", err.Error())
				h.jit, h.x86 = nil, nil
				return nil
			}
			if len(args) > 4 && args[4].Type() == js.TypeObject {
				o := args[4]
				on := func(name string) bool { v := o.Get(name); return v.IsUndefined() || v.Truthy() }
				a64wasm.SetOptions(on("loops"), on("follow"))
				x64wasm.SetOptions(on("loops"), on("follow"))
				wasm.Chaining = on("chain")
			}
			for _, j := range h.jits() {
				j.Timed = args[1].String() == "timed"
				if len(args) > 3 {
					if hot := args[2].Int(); hot > 0 {
						j.Hot = uint32(hot)
					}
					if spec := args[3].Int(); spec >= 0 {
						j.Spec = spec
					}
				}
			}
			rt := func(j *wasm.JS) map[string]any {
				return map[string]any{"run": j.Run, "flush": j.FlushRuntime, "exports": j.Runtime, "slots": j.Slots}
			}
			return js.ValueOf(map[string]any{"a64": rt(h.jit), "x64": rt(h.x86), "clear": h.jit.Clear})
		}),
		// miss(isa, cpu, regs, why, flushed, pcLo, pcHi, hp, spaces,
		// budgetLo, budgetHi) is what a translator's run left (isa 0 for
		// AArch64, 1 for x86-64): why is what run returned, and hp and
		// spaces what it left in its memory. flushed says that the worker
		// called the runtimes' flush since it last called this module:
		// what this module knows of the mappings goes. It returns
		// wasm.JIT.MissAt's result.
		"miss": fn(func(a []js.Value) any {
			h.flushed(a[4])
			j := h.jit
			if a[0].Int() == 1 {
				j = h.x86
			}
			word := func(lo, hi js.Value) uint64 { return uint64(lo.Float()) | uint64(hi.Float())<<32 }
			return j.MissAt(uint32(a[1].Int()), uint32(a[2].Int()), a[3].Int(), word(a[5], a[6]), int64(a[7].Int()), uint32(a[8].Int()), word(a[9], a[10]))
		}),
		"flushed": fn(func(a []js.Value) any { h.flushed(js.ValueOf(true)); return nil }),
		"jitStats": js.FuncOf(func(js.Value, []js.Value) any {
			if h.jit == nil {
				return nil
			}
			b, _ := json.Marshal(map[string]any{"a64": h.jit.Stats, "x64": h.x86.Stats})
			return string(b)
		}),
		// heap says, in bytes, what this module's memory holds: guest is the
		// copy of the guest's memory, live what the collector last found in
		// use (the copy included), inUse what is allocated now, limit what
		// the collector keeps it under, and collections how often it ran.
		"heap": js.FuncOf(func(js.Value, []js.Value) any {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
			metrics.Read(live)
			b, _ := json.Marshal(map[string]uint64{
				"guest": uint64(len(h.ram)), "live": live[0].Value.Uint64(), "inUse": m.HeapAlloc, "memory": m.Sys,
				"limit": h.limit, "collections": uint64(m.NumGC), "pause": m.PauseTotalNs / 1e6,
			})
			return string(b)
		}),
		"run":    fn(func(a []js.Value) any { return h.cpu.Run(u64(a[0]), u64(a[1])) }),
		"runX64": fn(func(a []js.Value) any { return h.cpu.RunX64(u64(a[0]), u64(a[1])) }),
		"flush": fn(func(a []js.Value) any {
			h.cpu.Flush(u64(a[0]), u64(a[1]))
			for _, j := range h.jits() {
				j.Flush(u64(a[0]), u64(a[1]))
			}
			return nil
		}),
		"clear": fn(func(a []js.Value) any { h.cpu.Clear(); return nil }),
		"setISA": fn(func(a []js.Value) any {
			mask := h.cpu.SetISA(u64(a[0]))
			if h.jit != nil && mask != h.isa {
				h.isa = mask
				h.jit.Reset()
			}
			return str(mask)
		}),
		"x64ISA": fn(func(a []js.Value) any { return str(h.cpu.X64ISA()) }),
		"setX64ISA": fn(func(a []js.Value) any {
			mask := h.cpu.SetX64ISA(u64(a[0]))
			if h.x86 != nil {
				h.x86.Reset()
			}
			return str(mask)
		}),
		"loadSegment": fn(func(a []js.Value) any {
			return str(h.cpu.LoadSegment(u64(a[0]), uint32(u64(a[1])), uint32(u64(a[2]))))
		}),
	}
	js.Global().Set("roometteCPU", js.ValueOf(api))
	select {}
}
