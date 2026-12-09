//go:build arm64 || amd64

package kernel

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/host"
)

// atom is an instruction of the threads proposal with an offset.
func atom(sub byte, off uint64) []byte { return cat([]byte{0xfe, sub, 0}, leb(off)) }

// The forms of an atomic access: the type of its value and its width.
var atomForms = []struct {
	name  string
	t     ValType
	width int
}{{"i32", I32, 4}, {"i64", I64, 8}, {"i32.8", I32, 1}, {"i32.16", I32, 2}, {"i64.8", I64, 1}, {"i64.16", I64, 2}, {"i64.32", I64, 4}}

var atomKinds = []string{"load", "store", "add", "sub", "and", "or", "xor", "xchg", "cmpxchg"}

// atomModule has a function for every atomic access, in several shapes:
// with its operands in the registers of locals, and with one or another
// of them computed, which puts them in the registers that the machine
// would like for itself.
func atomModule(is64 bool, off uint64) tmod {
	a := I32
	if is64 {
		a = I64
	}
	// computed is local i of type t, in a register of the operand stack.
	computed := func(i uint64, t ValType) []byte {
		if t == I64 {
			return cat(get(i), i64c(0), []byte{0x84})
		}
		return cat(get(i), i32c(0), []byte{0x72})
	}
	m := tmod{is64: is64, shared: true}
	for f, form := range atomForms {
		for k, kind := range atomKinds {
			sub := byte(0x10 + 7*k + f)
			params, results := []ValType{a}, []ValType{form.t}
			switch kind {
			case "load":
			case "store":
				params, results = []ValType{a, form.t}, nil
			case "cmpxchg":
				params = []ValType{a, form.t, form.t}
			default:
				params = []ValType{a, form.t}
			}
			for shape := range 1 << len(params) {
				var body []byte
				for i, t := range params {
					if shape&(1<<i) != 0 {
						body = cat(body, computed(uint64(i), t))
					} else {
						body = cat(body, get(uint64(i)))
					}
				}
				m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("%s.%s.%d", form.name, kind, shape), params: params, results: results, body: cat(body, atom(sub, off))})
			}
		}
	}
	m.funcs = append(m.funcs,
		tfunc{name: "fence", body: []byte{0xfe, 3, 0}},
		// The value stays where it was, under what the access returned.
		tfunc{name: "under", params: []ValType{a, I64}, results: []ValType{I64}, body: cat(
			get(1), i64c(1), []byte{0x7c}, get(0), get(1), atom(0x1f, off), []byte{0x7c})},
	)
	return m
}

func TestAtomicAccesses(t *testing.T) {
	const gib = 1 << 30
	defer func(lse bool) { setAtomicLSE(lse) }(hostAtomicLSE())
	t.Logf("the host has the atomic instructions of ARMv8.1: %t", hostAtomicLSE())
	for _, c := range []struct {
		name      string
		is64      bool
		size, off uint64
	}{{"32", false, pageSize, 8}, {"64", true, pageSize, 8}, {"64 far", true, 3 * gib, 2*gib + 16}, {"64 above 4 GiB", true, 5 * gib, 8}} {
		for _, lse := range []bool{false, true} {
			if lse && !hostAtomicLSE() {
				continue
			}
			setAtomicLSE(lse)
			mod, err := Decode(atomModule(c.is64, c.off).bytes())
			if err != nil {
				t.Fatal(err)
			}
			reserved, err := host.Reserve(mod.Reserve(c.size))
			if err != nil {
				t.Fatal(err)
			}
			data := reserved[:c.size]
			if err := host.Commit(data); err != nil {
				t.Fatal(err)
			}
			// The accesses of an instance that stays alone on its
			// memory do the same, with other instructions.
			for _, alone := range []bool{false, true} {
				inst, err := Instantiate(mod, Options{Memory: data, Alone: alone})
				if err != nil {
					t.Fatal(err)
				}
				atomicAccesses(t, fmt.Sprintf("%s, lse %t, alone %t", c.name, lse, alone), inst, data, c.size-64-c.off, c.off)
				if _, err := inst.Clone(nil); (err != nil) != alone {
					t.Errorf("%s: another instance of one that is alone %t: %v", c.name, alone, err)
				}
				inst.Close()
			}
			host.Release(reserved)
		}
	}
}

func atomicAccesses(t *testing.T, name string, inst *Instance, data []byte, at, off uint64) {
	word := data[at+off:][:8]
	values := []uint64{0, 1, 0x7f, 0x80, 0xff, 0x1234, 0x8000, 0xffff, 0x12345678, 0x80000000, 0xffffffff, 0x123456789abcdef0, 0x8000000000000000, 0xffffffffffffffff}
	task := inst.NewTask()
	call := func(fn string, args ...uint64) uint64 {
		t.Helper()
		index, ok := inst.Func(fn)
		if !ok {
			t.Fatalf("%s: no function %s", name, fn)
		}
		v, err := task.Call(index, args...)
		if err != nil {
			t.Fatalf("%s: %s%x: %v", name, fn, args, err)
		}
		return v
	}
	run(t, inst, "fence")
	for _, form := range atomForms {
		mask := uint64(1)<<(8*form.width) - 1
		if form.width == 8 {
			mask = 1<<64 - 1
		}
		result := mask
		if form.t == I32 {
			result = 1<<32 - 1 // what else the register holds does not count
		}
		for k, kind := range atomKinds {
			shapes := 4
			if kind == "load" {
				shapes = 2
			} else if kind == "cmpxchg" {
				shapes = 8
			}
			for shape := range shapes {
				fn := fmt.Sprintf("%s.%s.%d", form.name, kind, shape)
				for _, before := range values {
					for _, x := range values {
						for _, y := range []uint64{before, x, 0x5555555555555555} {
							binary.LittleEndian.PutUint64(word, before)
							var got, want, after uint64
							old := before & mask
							switch kind {
							case "load":
								got, want, after = call(fn, at), old, old
							case "store":
								call(fn, at, x)
								after = x
							case "cmpxchg":
								got, want, after = call(fn, at, y, x), old, old
								if old == y&mask {
									after = x
								}
							default:
								got, want = call(fn, at, x), old
								after = [...]uint64{old + x, old - x, old & x, old | x, old ^ x, x}[k-2]
							}
							after = before&^mask | after&mask
							if got&result != want || binary.LittleEndian.Uint64(word) != after {
								t.Fatalf("%s: %s(%#x, %#x) on %#x = %#x and leaves %#x, want %#x and %#x", name, fn, x, y, before, got&result, binary.LittleEndian.Uint64(word), want, after)
							}
							if kind != "cmpxchg" {
								break
							}
						}
						if kind == "load" {
							break
						}
					}
				}
			}
		}
	}
	binary.LittleEndian.PutUint64(word, 40)
	if got := call("under", at, 2); got != 43 || binary.LittleEndian.Uint64(word) != 42 {
		t.Fatalf("%s: under = %d, leaves %d", name, got, binary.LittleEndian.Uint64(word))
	}
}

// Instances on one memory, each on its goroutine: they count together with
// an atomic add, and one at a time under a lock that an atomic compare and
// exchange takes.
func TestAtomicInstances(t *testing.T) {
	const rounds = 200000
	i32, none := []ValType{I32}, []ValType(nil)
	m := tmod{shared: true, funcs: []tfunc{
		{name: "count", params: i32, results: none, body: cat(
			loop(void),
			// One more at 64, atomically.
			i32c(64), i32c(1), atom(0x1e, 0), []byte{0x1a},
			// The lock at 72: 0 to 1, or again.
			loop(void), i32c(72), i32c(0), i32c(1), atom(0x48, 0), brIf(0), end,
			// One more at 80 with a plain load and store, and the lock is free.
			i32c(80), i32c(80), mem(0x28, 0), i32c(1), []byte{0x6a}, mem(0x36, 0),
			i32c(72), i32c(0), atom(0x17, 0),
			get(0), i32c(1), []byte{0x6b}, tee(0), brIf(0), end)},
	}}
	mod, err := Decode(m.bytes())
	if err != nil {
		t.Fatal(err)
	}
	for _, detached := range []bool{false, true} {
		data := make([]byte, pageSize)
		first, err := Instantiate(mod, Options{Memory: data, Detached: detached})
		if err != nil {
			t.Fatal(err)
		}
		insts := []*Instance{first}
		for range 3 {
			c, err := first.Clone(nil)
			if err != nil {
				t.Fatal(err)
			}
			insts = append(insts, c)
		}
		var wg sync.WaitGroup
		for _, inst := range insts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fn, _ := inst.Func("count")
				if _, err := inst.NewTask().Call(fn, rounds); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		first.Close()
		want := uint32(rounds * len(insts))
		if a, b := binary.LittleEndian.Uint32(data[64:]), binary.LittleEndian.Uint32(data[80:]); a != want || b != want {
			t.Fatalf("detached %t: counted %d atomically and %d under the lock, want %d", detached, a, b, want)
		}
	}
}

// Code that runs detached does not keep the Go runtime from stopping the
// goroutines: a collection of garbage finishes while an instance loops
// without calling the host.
func TestDetached(t *testing.T) {
	m := tmod{shared: true, funcs: []tfunc{
		{name: "spin", body: cat(loop(void), i32c(64), atom(0x10, 0), []byte{0x45}, brIf(0), end)},
		{name: "set", body: cat(i32c(64), i32c(1), atom(0x17, 0))},
	}}
	mod, err := Decode(m.bytes())
	if err != nil {
		t.Fatal(err)
	}
	inst, err := Instantiate(mod, Options{Memory: make([]byte, pageSize), Detached: true})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	other, err := inst.Clone(nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(t, inst, "spin")
	}()
	time.Sleep(10 * time.Millisecond)
	for range 3 {
		runtime.GC()
	}
	run(t, other, "set")
	<-done
}

func TestWaitAndNotify(t *testing.T) {
	// Waits sleep in futexes, where the system has them, while the host
	// runs as many goroutines at once as there are instances, and in
	// channels with more instances than that.
	t.Run("sleep", func(t *testing.T) { testWaitAndNotify(t, 1<<20, 0) })
	t.Run("channel", func(t *testing.T) { testWaitAndNotify(t, 0, 0) })
	// A goroutine looks for its notification before it sleeps: for longer
	// than any wait here takes, so that each ends while it looks.
	t.Run("look", func(t *testing.T) { testWaitAndNotify(t, 1<<20, time.Minute) })
}

func testWaitAndNotify(t *testing.T, procs int32, look time.Duration) {
	i32, i64 := []ValType{I32}, []ValType{I64}
	m := tmod{shared: true, funcs: []tfunc{
		{name: "wait32", params: []ValType{I32, I32, I64}, results: i32, body: cat(get(0), get(1), get(2), atom(1, 4))},
		{name: "wait64", params: []ValType{I32, I64, I64}, results: i32, body: cat(get(0), get(1), get(2), atom(2, 8))},
		{name: "notify", params: []ValType{I32, I32}, results: i32, body: cat(get(0), get(1), atom(0, 4))},
		{name: "set", params: []ValType{I32, I64}, body: cat(get(0), get(1), atom(0x18, 8))},
		{name: "get", params: i32, results: i64, body: cat(get(0), atom(0x11, 8))},
	}}
	mod, err := Decode(m.bytes())
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	inst, err := Instantiate(mod, Options{Memory: make([]byte, pageSize), Detached: true, Done: stop})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	inst.waiters.procs = procs
	inst.waiter.look.d = look
	const never = 1<<64 - 1
	run(t, inst, "set", 64, 5)
	if got := run(t, inst, "wait32", 68, 4, never); uint32(got) != waitOther {
		t.Errorf("wait32 for another value = %d", uint32(got))
	}
	if got := run(t, inst, "wait64", 64, 4, never); uint32(got) != waitOther {
		t.Errorf("wait64 for another value = %d", uint32(got))
	}
	start := time.Now()
	if got := run(t, inst, "wait64", 64, 5, 20e6); uint32(got) != waitTimeout || time.Since(start) < 20*time.Millisecond {
		t.Errorf("wait64 with a timeout = %d after %v", uint32(got), time.Since(start))
	}
	if got := run(t, inst, "wait32", 68, 5, 0); uint32(got) != waitTimeout {
		t.Errorf("wait32 for no time = %d", uint32(got))
	}
	if got := run(t, inst, "notify", 68, 1); uint32(got) != 0 {
		t.Errorf("notify with nobody waiting = %d", uint32(got))
	}
	// Three wait at one address; a notification wakes as many as it says.
	results := make(chan uint64, 3)
	var others []*Instance
	for range 3 {
		c, err := inst.Clone(nil)
		if err != nil {
			t.Fatal(err)
		}
		c.waiter.look.d = look
		others = append(others, c)
		go func() { results <- run(t, c, "wait32", 68, 5, never) }()
	}
	waiting := func(at uint64) int {
		inst.waiters.Lock()
		defer inst.waiters.Unlock()
		return len(inst.waiters.at[at])
	}
	for waiting(72) < 3 {
		time.Sleep(time.Millisecond)
	}
	if got := run(t, inst, "notify", 68, 2); uint32(got) != 2 {
		t.Errorf("notify of two = %d", uint32(got))
	}
	for range 2 {
		if got := <-results; uint32(got) != waitWoken {
			t.Errorf("woken wait32 = %d", uint32(got))
		}
	}
	if n := waiting(72); n != 1 {
		t.Errorf("%d still wait, want 1", n)
	}
	// The host sleeps as an instance waits.
	word := uint32(run(t, inst, "get", 64)) // at 72
	if inst.Sleep(72, word+1, time.Minute) != true {
		t.Errorf("Sleep for another value ended with its time")
	}
	slept := make(chan bool)
	go func() { slept <- inst.Sleep(72, word, time.Minute) }()
	for waiting(72) < 2 {
		time.Sleep(time.Millisecond)
	}
	if got := others[0].Notify(72, 9); got != 2 {
		t.Errorf("notify of all = %d", got)
	}
	if !<-slept {
		t.Errorf("notified Sleep ended with its time")
	}
	if got := <-results; uint32(got) != waitWoken {
		t.Errorf("woken wait32 = %d", uint32(got))
	}
	if inst.Sleep(72, word, time.Millisecond) {
		t.Errorf("Sleep ended before its time")
	}
	// The host listens as an instance waits.
	wake := inst.Listen(72)
	if got := others[0].Notify(72, 9); got != 1 {
		t.Errorf("notify of the listener = %d", got)
	}
	<-wake
	inst.Unlisten(72)
	inst.Listen(72)
	inst.Unlisten(72)
	if n := waiting(72); n != 0 {
		t.Errorf("%d still wait, want none", n)
	}
	// An address that is not aligned, or not in the memory.
	for _, at := range []uint64{66, pageSize} {
		fn, _ := inst.Func("notify")
		if _, err := inst.NewTask().Call(fn, at, 1); err == nil {
			t.Errorf("notify at %d: no trap", at)
		}
	}
	// Done ends a goroutine that waits, once it sleeps.
	others[1].waiter.look.d = min(look, LookLongest)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		run(t, others[1], "wait32", 68, 5, never)
		t.Error("the wait returned")
	}()
	for waiting(72) < 1 {
		time.Sleep(time.Millisecond)
	}
	close(stop)
	<-ended
}

// WhenIdle runs as a wait goes to sleep, in a futex or on a channel, and
// again each time it has slept that much longer, until a notification or
// its time ends it.
func TestWhenIdle(t *testing.T) {
	for _, c := range []struct {
		name  string
		procs int32
	}{{"sleep", 1 << 20}, {"channel", 0}} {
		t.Run(c.name, func(t *testing.T) {
			m := tmod{shared: true, funcs: []tfunc{
				{name: "wait32", params: []ValType{I32, I32, I64}, results: []ValType{I32}, body: cat(get(0), get(1), get(2), atom(1, 0))},
			}}
			mod, err := Decode(m.bytes())
			if err != nil {
				t.Fatal(err)
			}
			stop := make(chan struct{})
			defer close(stop)
			inst, err := Instantiate(mod, Options{Memory: make([]byte, pageSize), Detached: true, Done: stop})
			if err != nil {
				t.Fatal(err)
			}
			defer inst.Close()
			inst.waiters.procs = c.procs
			var idle atomic.Int32
			inst.WhenIdle(40*time.Millisecond, func() { idle.Add(1) })
			// Once as it sleeps, and not for a wait that does not.
			if got := run(t, inst, "wait32", 64, 1, 5e6); uint32(got) != waitOther || idle.Load() != 0 {
				t.Errorf("wait for another value = %d with %d idle", uint32(got), idle.Load())
			}
			if got := run(t, inst, "wait32", 64, 0, 5e6); uint32(got) != waitTimeout || idle.Load() != 1 {
				t.Errorf("short wait = %d with %d idle", uint32(got), idle.Load())
			}
			// And after 40 and 80 ms of a wait of 100.
			if got := run(t, inst, "wait32", 64, 0, 100e6); uint32(got) != waitTimeout || idle.Load() != 4 {
				t.Errorf("long wait = %d with %d idle, want 3 more", uint32(got), idle.Load()-1)
			}
			// One for ever, until a notification.
			done := make(chan uint64)
			go func() { done <- run(t, inst, "wait32", 64, 0, 1<<64-1) }()
			for idle.Load() < 6 {
				time.Sleep(time.Millisecond)
			}
			if n := inst.Notify(64, 1); n != 1 {
				t.Errorf("notify = %d", n)
			}
			if got := <-done; uint32(got) != waitWoken {
				t.Errorf("notified wait = %d", uint32(got))
			}
		})
	}
}

// A module with passive data: its start function writes them to the
// memory, once for all instances, as a linker's does for a shared memory.
func TestMemoryInit(t *testing.T) {
	m := tmod{shared: true, passive: [][]byte{[]byte("0123456789"), []byte("abc")}, start: 1, funcs: []tfunc{
		{name: "start", body: cat(
			// The first instance finds 0 at 64 and leaves 2.
			i32c(64), i32c(0), i32c(1), atom(0x48, 0), if_(void),
			i32c(64), i32c(1), i64c(-1), atom(1, 0), []byte{0x1a},
			else_,
			i32c(128), i32c(2), i32c(5), []byte{0xfc, 8, 0, 0},
			i32c(133), i32c(0), i32c(3), []byte{0xfc, 8, 1, 0},
			i32c(64), i32c(2), atom(0x17, 0),
			i32c(64), i32c(-1), atom(0, 0), []byte{0x1a},
			end,
			[]byte{0xfc, 9, 0})},
		{name: "init", params: []ValType{I32, I32, I32}, body: cat(get(0), get(1), get(2), []byte{0xfc, 8, 0, 0})},
		{name: "other", params: []ValType{I32, I32, I32}, body: cat(get(0), get(1), get(2), []byte{0xfc, 8, 1, 0})},
	}}
	mod, err := Decode(m.bytes())
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, pageSize)
	inst, err := Instantiate(mod, Options{Memory: data})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	if got := string(data[128:136]); got != "23456abc" {
		t.Fatalf("memory after the start: %q", got)
	}
	clear(data[128:136])
	c, err := inst.Clone(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data[128:136]); got != "\x00\x00\x00\x00\x00\x00\x00\x00" {
		t.Fatalf("the second instance wrote the data again: %q", got)
	}
	for _, x := range []*Instance{inst, c} {
		run(t, x, "other", 200, 1, 2)
		run(t, x, "init", 300, 0, 0)
		for _, args := range [][]uint64{{300, 0, 1}, {pageSize + 1, 0, 0}} {
			fn, _ := x.Func("init")
			if _, err := x.NewTask().Call(fn, args...); err == nil {
				t.Errorf("init%v of dropped data: no trap", args)
			}
		}
		fn, _ := x.Func("other")
		for _, args := range [][]uint64{{300, 2, 2}, {pageSize - 1, 0, 2}} {
			if _, err := x.NewTask().Call(fn, args...); err == nil {
				t.Errorf("other%v: no trap", args)
			}
		}
	}
	if got := string(data[200:202]); got != "bc" {
		t.Fatalf("memory after init: %q", got)
	}
}

// A waiter that sleeps counts as awake as soon as it is notified, before
// its goroutine runs again: one that looks meanwhile sees that the host has
// a processor less to spare. It is counted once, whoever says first that it
// is awake.
func TestNotifiedCountsAsAwake(t *testing.T) {
	w := &waiters{procs: 1}
	w.c = &w.own
	x := w.newWaiter()
	w.join()
	w.join()
	w.add(64, x)
	w.sleeps(x)
	if !w.mayLook() {
		t.Fatal("no look beside a waiter that sleeps")
	}
	if n := w.notify(64, 1); n != 1 {
		t.Fatalf("notified %d", n)
	}
	if w.mayLook() || w.c.sleeping.Load() != 0 {
		t.Errorf("a notified waiter still sleeps: %d", w.c.sleeping.Load())
	}
	w.wakes(x)
	if got := w.c.sleeping.Load(); got != 0 {
		t.Errorf("%d sleep once the waiter runs", got)
	}
	// One that looked when it was notified never slept.
	<-x.wake
	w.add(64, x)
	w.notify(64, 1)
	if got := w.c.sleeping.Load(); got != 0 {
		t.Errorf("%d sleep after a notification of one that looks", got)
	}
}
