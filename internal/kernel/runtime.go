//go:build arm64 || amd64

package kernel

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sort"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
)

// swap runs compiled code, starting at resume, until it leaves for the host.
func swap(resume uintptr, ctx unsafe.Pointer)

// A HostFunc is an imported function or the host's side of a hook. args has
// the first eight general arguments, then the first eight floating-point
// ones; more general ones are read with Task.StackArg. An import leaves its
// result in args[0]. A hook that answers for its function does too, and
// returns true.
type HostFunc func(t *Task, args []uint64) bool

// Options are what an instance needs besides its module.
type Options struct {
	// Memory is the module's memory, at least as large as the module
	// asks for and a whole number of pages. Compiled code does not check
	// its accesses: as much address space from the start of Memory on as
	// Module.Reserve says must be the instance's, so that a wrong one
	// faults.
	Memory []byte
	// Import returns the host's function for an import, or nil.
	Import func(module, name string, ft FuncType) HostFunc
	// Hooks are functions of the module, by the name they are exported
	// under, that ask the host before they run.
	Hooks map[string]HookFunc
	// Switch names the import, if any, that switches from one task to
	// another and that compiled code may answer by itself (seats.go).
	Switch string
	// StackSize is how much stack a task gets, 512 KiB if it is 0.
	StackSize int
	// Alone is for an instance of a shared memory that stays the only
	// one: there is no Clone of it, and nothing but its own goroutine
	// touches what its atomic accesses reach, so they are compiled as
	// plain accesses, which cost less.
	Alone bool
	// Detached is for an instance that runs beside others on its memory
	// (Clone): its code and theirs run without the Go runtime waiting for
	// them when it stops the goroutines. It costs something whenever the
	// code leaves for the host.
	Detached bool
	// Done, when it is closed, ends the goroutine of an instance that
	// waits for another (memory.atomic.wait).
	Done <-chan struct{}
}

// A HookFunc is the host's side of a hook. With CanReturn it may answer for
// the function. With AtLeast the function asks only if its parameter Arg is
// that much or more, as an unsigned number: the compiled code checks, so a
// call that the host would only decline costs nothing.
type HookFunc struct {
	Func      HostFunc
	CanReturn bool
	Arg       int
	AtLeast   uint64
}

type tableEntry struct{ code, typeID uint64 }

// An Instance is a compiled module with its state.
type Instance struct {
	Module *Module
	mem    []byte
	code   []byte
	// unwatch ends the recovery from the code's memory faults.
	unwatch func()
	ctx     []uint64
	table   []tableEntry
	starts  []uintptr // the address of every function
	resume  uintptr
	task    uintptr
	host    []HostFunc // of the imports
	hooks   []HostFunc
	stack   int
	next    *Task            // what a host function switched to
	seats   []seat           // of tasks that wait, if compiled code switches
	tasks   map[uint64]*Task // by their numbers
	taskID  uint64

	// For a shared memory: who waits at its addresses, with the instance's
	// own place among them, and the data segments it has dropped.
	waiters  *waiters
	waiter   *waiter
	dropped  []bool
	detached bool
	alone    bool // no Clone: the code's atomic accesses are plain ones
	done     <-chan struct{}
	// What runs once a wait has slept for idleAfter (WhenIdle).
	idle      func()
	idleAfter time.Duration
}

// A Task is a thread of control in an instance, with a stack of its own.
// Only one task of an instance runs at a time: the one that Run was called
// with, until a host function switches to another.
type Task struct {
	inst   *Instance
	id     uint64
	stack  []byte
	sp     uintptr    // while the task is not in compiled code
	skip   int        // words between the saved registers and the arguments
	target uint64     // the function it starts with
	args   [16]uint64 // what it finds when it runs next: its arguments, or its import's result
	parked bool       // it waits in an import for a switch back to it
}

const (
	pageSize     = 1 << 16
	stackReserve = 16 << 10 // room for entry and exit stubs below the compiled stack
)

// Instantiate compiles m and gives it its state.
func Instantiate(m *Module, o Options) (result *Instance, err error) {
	if len(m.Mems) != 1 || len(m.Tables) > 1 || m.ImportedGlobals != 0 {
		return nil, errors.New("kernel: a module with other than one memory, at most one table and its own globals")
	}
	if len(o.Memory)%pageSize != 0 || uint64(len(o.Memory)/pageSize) < m.Mems[0].Min {
		return nil, errors.New("kernel: memory smaller than the module needs")
	}
	if m.Mems[0].HasMax && uint64(len(o.Memory)/pageSize) > m.Mems[0].Max {
		return nil, errors.New("kernel: memory larger than the module allows")
	}
	if cap(o.Memory) == 0 {
		return nil, errors.New("kernel: zero-page memory needs a reserved address range")
	}
	mode := modeOf(m, uint64(len(o.Memory)))
	if uint64(len(o.Memory)) > m.MaxMemory() {
		return nil, errors.New("kernel: memory larger than the module addresses")
	}
	if mode.wide && uint64(cap(o.Memory)) < mode.reserve() {
		return nil, fmt.Errorf("kernel: memory of %d bytes needs %d bytes of reserved address range", len(o.Memory), mode.reserve())
	}
	// Check all active segments before writing to the caller's memory.
	for _, d := range m.Datas {
		if _, ok := d.Offset.offset(mode.mem64, len(d.Bytes), len(o.Memory)); !d.Passive && !ok {
			return nil, errors.New("kernel: data outside the memory")
		}
	}
	if p := hostProblem(); p != "" {
		return nil, errors.New("kernel: " + p)
	}
	w := &waiters{procs: int32(runtime.GOMAXPROCS(0))}
	w.c = &w.own
	if o.Done != nil {
		w.c = &process
	}
	inst := &Instance{Module: m, mem: o.Memory, stack: o.StackSize, alone: o.Alone, detached: o.Detached, done: o.Done,
		waiters: w, waiter: w.newWaiter(), dropped: make([]bool, len(m.Datas))}
	if inst.stack == 0 {
		inst.stack = 512 << 10
	} else if inst.stack < 0 {
		return nil, errors.New("kernel: negative task stack size")
	}
	c := newCompiler(m, uint64(len(o.Memory)), o.Alone)
	for name, h := range o.Hooks {
		e, ok := m.Exports[name]
		if !ok || e.Kind != KindFunc || int(e.Index) < m.ImportedFuncs {
			return nil, fmt.Errorf("kernel: no function %q to hook", name)
		}
		c.hooks[int(e.Index)] = Hook{ID: len(inst.hooks), CanReturn: h.CanReturn, Arg: h.Arg, AtLeast: h.AtLeast}
		inst.hooks = append(inst.hooks, h.Func)
	}
	if inst.host, err = resolve(m, o.Import); err != nil {
		return nil, err
	}

	fn := 0
	for _, im := range m.Imports {
		if im.Kind != KindFunc {
			continue
		}
		if ft := m.Types[m.Funcs[fn]]; o.Switch != "" && im.Name == o.Switch && len(ft.Params) == 4 {
			c.switches = fn
			inst.seats = make([]seat, seatCount)
		}
		fn++
	}
	st, err := c.module()
	if err != nil {
		return nil, err
	}
	code, unit := c.bytes()
	mapped, err := host.MapCode((len(code) + 1<<16) &^ (1<<16 - 1))
	if err != nil {
		return nil, err
	}
	// The kernel's code is megabytes that it runs all over: huge pages
	// take fewer faults to fill and fewer entries of the processor's
	// translation cache to run.
	host.PreferHuge(mapped)
	host.BeginWrite()
	copy(mapped, code)
	host.EndWrite(unsafe.Pointer(&mapped[0]), len(code))
	inst.code = mapped
	defer func() {
		if result == nil {
			inst.Close()
		}
	}()
	base := uintptr(unsafe.Pointer(&mapped[0]))
	for _, s := range c.starts {
		inst.starts = append(inst.starts, base+uintptr(s*unit))
	}
	inst.resume, inst.task = base+uintptr(st.resume*unit), base+uintptr(st.task*unit)
	if host.PerfMap {
		inst.nameCode(base, base+uintptr(len(code)), &st, unit)
	}
	if len(c.starts) > m.ImportedFuncs {
		// The functions' code, after the stubs, to its end: a fault of a
		// stub is not one to go on from.
		inst.unwatch = host.WatchFaults(base+uintptr(c.starts[m.ImportedFuncs]*unit), base+uintptr(len(code)), base+uintptr(st.fault*unit))
	}

	inst.ctx = make([]uint64, ctxGlobals+len(m.Globals)+2*m.ImportedFuncs)
	inst.ctx[ctxMem] = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(o.Memory))))
	inst.ctx[ctxMemBytes] = uint64(len(o.Memory))
	inst.ctx[ctxMemPages] = uint64(len(o.Memory) / pageSize)
	inst.ctx[ctxMemMask] = 1<<32 - 1
	if mode.wide {
		inst.ctx[ctxMemMask] = 1<<mode.maskBits - 1
	}
	if len(m.Tables) == 1 {
		inst.table = make([]tableEntry, m.Tables[0].Min)
		for i := range inst.table {
			inst.table[i].typeID = math.MaxUint64
		}
		inst.ctx[ctxTable] = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(inst.table))))
		inst.ctx[ctxTableLen] = uint64(len(inst.table))
	}
	for _, e := range m.Elems {
		if e.Passive {
			continue
		}
		at, ok := e.Offset.offset(mode.table64, len(e.Funcs), len(inst.table))
		if !ok {
			return nil, errors.New("kernel: elements outside the table")
		}
		for i, fn := range e.Funcs {
			if int(fn) >= len(m.Funcs) {
				return nil, errors.New("kernel: element that is no function")
			}
			inst.table[at+i] = tableEntry{uint64(inst.starts[fn]), uint64(c.typeIDs[m.Funcs[fn]])}
		}
	}
	for _, d := range m.Datas {
		if !d.Passive {
			copy(o.Memory[d.Offset.Value:], d.Bytes)
		}
	}
	if err := inst.begin(); err != nil {
		return nil, err
	}
	w.join()
	if o.Done != nil {
		go w.end(o.Done)
	}
	return inst, nil
}

// nameCode names the code from base to end in the host's perf map: the
// stubs and each function.
func (inst *Instance) nameCode(base, end uintptr, st *stubs, unit int) {
	m := inst.Module
	own := inst.starts[m.ImportedFuncs:]
	host.NameCodes(func(add func(uintptr, int, string)) {
		if len(own) > 0 {
			// The stubs, each up to the next: those of the imports, the
			// runtime's own after the module's, by what they call.
			stubs := []struct {
				at   int
				name string
			}{{0, "exit to the host"}, {st.resume, "resume"}, {st.ask, "ask the host"}, {st.fault, "fault"},
				{st.task, "task"}, {st.copy, "memory.copy"}, {st.fill, "memory.fill"}}
			funcs := 0
			for _, im := range m.Imports {
				if im.Kind == KindFunc && funcs < len(st.imports) {
					stubs = append(stubs, struct {
						at   int
						name string
					}{st.imports[funcs], "import " + im.Name})
					funcs++
				}
			}
			for i, name := range [...]string{"notify", "wait32", "wait64", "memory.init", "data.drop"} {
				if funcs+i < len(st.imports) {
					stubs = append(stubs, struct {
						at   int
						name string
					}{st.imports[funcs+i], "runtime " + name})
				}
			}
			sort.Slice(stubs, func(i, j int) bool { return stubs[i].at < stubs[j].at })
			for i, s := range stubs {
				next := own[0]
				if i+1 < len(stubs) {
					next = base + uintptr(stubs[i+1].at*unit)
				}
				if start := base + uintptr(s.at*unit); start < next {
					add(start, int(next-start), "kernel:stub "+s.name)
				}
			}
		}
		for i, start := range own {
			next := end
			if i+1 < len(own) {
				next = own[i+1]
			}
			name := m.FuncName(m.ImportedFuncs + i)
			if name == "" {
				name = fmt.Sprintf("function%d", m.ImportedFuncs+i)
			}
			add(start, int(next-start), "kernel:"+name)
		}
	})
}

// resolve asks for the host's function for each of the module's imports.
func resolve(m *Module, imports func(module, name string, ft FuncType) HostFunc) (host []HostFunc, err error) {
	for _, im := range m.Imports {
		if im.Kind != KindFunc {
			continue
		}
		var h HostFunc
		if imports != nil {
			h = imports(im.Module, im.Name, m.Types[im.Type])
		}
		if h == nil {
			return nil, fmt.Errorf("kernel: nothing for import %s.%s", im.Module, im.Name)
		}
		host = append(host, h)
	}
	return host, nil
}

// With no imported globals, an active segment's offset must be a constant
// of the type that its memory or table is indexed with.
func (c Const) offset(is64 bool, size, limit int) (int, bool) {
	op := byte(0x41)
	if is64 {
		op = 0x42
	}
	return int(c.Value), c.Op == op && size <= limit && c.Value <= uint64(limit-size)
}

func (inst *Instance) constant(c Const) (uint64, error) {
	switch c.Op {
	case 0x41, 0x42, 0x43, 0x44:
		return c.Value, nil
	case 0xd2:
		if int(c.Value) < len(inst.starts) {
			return uint64(inst.starts[c.Value]), nil
		}
	case 0xd0:
		return 0, nil
	}
	return 0, errors.New("kernel: constant that depends on an import")
}

// Close gives the code's memory back. No task may be running.
func (inst *Instance) Close() {
	if inst.unwatch != nil {
		inst.unwatch()
		inst.unwatch = nil
	}
	if inst.code != nil {
		host.UnmapCode(inst.code)
		inst.code = nil
	}
}

// Func returns the index of an exported function.
func (inst *Instance) Func(name string) (int, bool) {
	e, ok := inst.Module.Exports[name]
	return int(e.Index), ok && e.Kind == KindFunc
}

// Global returns the value of an exported global.
func (inst *Instance) Global(name string) (uint64, bool) {
	e, ok := inst.Module.Exports[name]
	if !ok || e.Kind != KindGlobal || int(e.Index) >= len(inst.Module.Globals) {
		return 0, false
	}
	return inst.ctx[ctxGlobals+int(e.Index)], true
}

// SetNative has the compiled code call native code for the imported
// function module.name before it asks the host, and returns whether it
// will: the code gets the arguments in X0 to X7 and data in X8, may change
// X0 to X17 and the vector registers, keeps the other registers and the
// stack pointer, and returns the result in X0 and zero in X1, or anything
// else in X1 for the host to be asked as without it. On an x86-64 host the
// arguments are in RDI, RSI, RDX and RCX and data in RAX, the results in RAX
// and RDX, and it may change RAX, RCX, RDX, RSI, RDI, R10, R11 and the vector
// registers. It runs on the stack
// of the task that calls, which has room for a few hundred bytes. A code
// of zero has the host asked again. Another goroutine may call SetNative
// while the instance runs; the code sees the change at its next call.
func (inst *Instance) SetNative(module, name string, code, data uintptr) bool {
	slots := nativeSlots(inst.Module)
	i := 0
	for _, im := range inst.Module.Imports {
		if im.Kind != KindFunc {
			continue
		}
		if im.Module == module && im.Name == name {
			if slots[i] < 0 {
				return false
			}
			if code == 0 {
				atomic.StoreUint64(&inst.ctx[slots[i]], 0)
				return true
			}
			atomic.StoreUint64(&inst.ctx[slots[i]+1], uint64(data))
			atomic.StoreUint64(&inst.ctx[slots[i]], uint64(code))
			return true
		}
		i++
	}
	return false
}

// NewTask makes a task.
func (inst *Instance) NewTask() *Task {
	inst.taskID++
	t := &Task{inst: inst, id: inst.taskID, stack: make([]byte, inst.stack)}
	if inst.seats != nil {
		if inst.tasks == nil {
			inst.tasks = map[uint64]*Task{}
		}
		inst.tasks[t.id] = t
	}
	t.sp = t.top()
	return t
}

func (t *Task) top() uintptr {
	return (uintptr(unsafe.Pointer(&t.stack[0])) + uintptr(len(t.stack))) &^ 15
}

// StackArg returns general argument 8+i of the import that the host is
// running for the task.
func (t *Task) StackArg(i int) uint64 {
	return t.words(t.sp + savedFrame + 8*uintptr(i+stackArgSkip+t.skip))[0]
}

// words is the task's stack from address at on.
func (t *Task) words(at uintptr) []uint64 {
	b := t.stack[at-uintptr(unsafe.Pointer(&t.stack[0])):]
	return unsafe.Slice((*uint64)(unsafe.Pointer(&b[0])), len(b)/8)
}

// A Trap is a fault of the module's code. A memory fault is one that the
// host's processor raised, of an access that the code does not check: one
// beyond the memory, into the address space that it reserves (fault.go).
type Trap struct {
	Code int
	// Addr is where a memory fault was: an address of the module's
	// memory, or with Host one of the host's. Func is the function whose
	// code made it, by its name or its index.
	Addr uint64
	Host bool
	Func string
}

func (t *Trap) Error() string {
	s := "kernel: trap"
	if t.Code < len(trapNames) {
		s = "kernel: " + trapNames[t.Code]
	}
	if t.Code == trapFault {
		where := "memory"
		if t.Host {
			where = "host"
		}
		s += fmt.Sprintf(" at %s address %#x in %s", where, t.Addr, t.Func)
	}
	return s
}

// trap is a trap of the code, with what the context says of a memory
// fault.
func (inst *Instance) trap(code int) *Trap {
	t := &Trap{Code: code}
	if code != trapFault {
		return t
	}
	t.Addr = inst.ctx[ctxFaultAddr]
	if mem := inst.ctx[ctxMem]; t.Addr-mem < uint64(cap(inst.mem)) {
		t.Addr -= mem
	} else {
		t.Host = true
	}
	// The functions follow each other in the order of their indexes.
	pc, m := uintptr(inst.ctx[ctxFaultPC]), inst.Module
	own := inst.starts[m.ImportedFuncs:]
	fn := m.ImportedFuncs + sort.Search(len(own), func(i int) bool { return own[i] > pc }) - 1
	if t.Func = m.FuncName(fn); t.Func == "" {
		t.Func = fmt.Sprintf("function %d", fn)
	}
	return t
}

// begin puts the frame of a call of fn below sp: the task's saved registers,
// all zero, and the place where a task begins as the address to return to.
func (t *Task) begin(sp uintptr, fn int, args []uint64) (uintptr, error) {
	if fn < 0 || fn >= len(t.inst.starts) || len(args) > 8 {
		return 0, errors.New("kernel: no such function, or too many arguments")
	}
	if sp < uintptr(unsafe.Pointer(&t.stack[0]))+stackReserve+savedFrame {
		return 0, &Trap{Code: trapStack}
	}
	sp -= savedFrame
	frame := t.words(sp)[:savedFrame/8]
	clear(frame)
	frame[savedReturn] = uint64(t.inst.task)
	return sp, nil
}

// Call runs function fn on the task until it returns. Imports and hooks run
// on the calling goroutine in between; they may call the task again, or
// keep the task waiting for as long as they like, or never return.
func (t *Task) Call(fn int, args ...uint64) (uint64, error) {
	outer := t.sp
	sp, err := t.begin(outer, fn, args)
	if err != nil {
		return 0, err
	}
	t.sp = sp
	defer func() { t.sp = outer }()
	var a [16]uint64
	copy(a[:], args)
	return t.inst.run(t, uint64(t.inst.starts[fn]), a, false)
}

// Go makes the task start over: it runs fn(args) on an empty stack when it
// runs next, which is when Run is called with it or another task switches
// to it.
func (t *Task) Go(fn int, args ...uint64) error {
	sp, err := t.begin(t.top(), fn, args)
	if err != nil {
		return err
	}
	t.sp, t.skip, t.parked = sp, 0, false
	t.target = uint64(t.inst.starts[fn])
	t.args = [16]uint64{}
	copy(t.args[:], args)
	return nil
}

// Switch is for an import of the running task t: it leaves t waiting in the
// import and has next run instead. When a task later switches back to t, the
// import returns the value of that switch. A task that waits in no import
// begins its function, and the value is not used.
func (t *Task) Switch(next *Task, value uint64) {
	if next == t {
		return
	}
	if next.parked {
		next.args = [16]uint64{value}
	}
	t.inst.next = next
}

// Run runs task t, which Go prepared, and whatever tasks the host functions
// switch to, until the function of one of them returns or one traps.
func (inst *Instance) Run(t *Task) (uint64, error) {
	return inst.run(t, t.target, t.args, true)
}

// run runs t, beginning or continuing with a in the argument registers,
// until a function called by a task stub returns: the task's own, or the one
// that Call put on top of the stack. Only at the top may tasks switch.
func (inst *Instance) run(t *Task, target uint64, a [16]uint64, top bool) (uint64, error) {
	ctx := inst.ctx
	for {
		copy(ctx[ctxArgs:ctxArgs+16], a[:])
		ctx[ctxTarget] = target
		ctx[ctxSP] = uint64(t.sp)
		ctx[ctxLimit] = t.limit()
		ctx[ctxTask], ctx[ctxSeats] = t.id, 0
		if top && inst.seats != nil {
			ctx[ctxSeats] = uint64(uintptr(unsafe.Pointer(&inst.seats[0])))
		}
		if inst.detached {
			swapDetached(inst.resume, unsafe.Pointer(&ctx[0]))
		} else {
			swap(inst.resume, unsafe.Pointer(&ctx[0]))
		}
		if id := ctx[ctxTask]; id != t.id {
			t = inst.tasks[id] // the code switched
		}
		t.sp = uintptr(ctx[ctxSP])
		kind, which := ctx[ctxExit], ctx[ctxExitArg]
		copy(a[:], ctx[ctxArgs:ctxArgs+16])
		ctx[ctxExitArg] = 0
		switch kind {
		case exitDone:
			return a[0], nil
		case exitImport:
			if own := int(which) - len(inst.host); own >= 0 {
				if code := inst.own(own, a[:]); code >= 0 {
					return 0, &Trap{Code: code}
				}
				continue
			}
			skip := t.skip
			t.skip = 0
			inst.host[which](t, a[:])
			t.skip = skip
			if next := inst.next; next != nil {
				if !top {
					panic("kernel: a switch of tasks inside a call")
				}
				inst.next = nil
				t.parked, next.parked = true, false
				t, target, a = next, next.target, next.args
			}
		case exitHook:
			skip := t.skip
			t.skip = hookArgSkip
			answered := inst.hooks[which](t, a[:])
			t.skip = skip
			if answered {
				ctx[ctxExitArg] = 1
			}
		default:
			return 0, inst.trap(int(which))
		}
	}
}
