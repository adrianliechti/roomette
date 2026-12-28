//go:build arm64 || amd64

package kernel

import (
	"math/rand/v2"
	"testing"
)

// Tasks that switch to each other by name, some by themselves and some
// through the host: because one of the two numbers asks for it, because a
// name has the place of another, or because the host parked a task where the
// instance does not see it. Each keeps numbers in registers and on its stack
// over the switches, and gets the name of the task that switched to it.
func TestSeats(t *testing.T) {
	i64 := []ValType{I64}
	m := tmod{
		imports: []tfunc{
			{name: "switch", params: []ValType{I64, I64, I32, I32}, results: i64},
			{name: "after", params: []ValType{I64, I64}, results: i64},
		},
		funcs: []tfunc{
			// work(name): x = name; until next = after(name, x) is zero
			// { x = x*3 + switch(name, next, next>>62, 0) }; return x.
			{name: "work", params: i64, results: i64, locals: []ValType{I64, I64}, body: cat(
				get(0), set(1),
				loop(void),
				get(0), get(1), call(1), tee(2), i64c(0), []byte{0x52}, []byte{0x04, void}, // != 0, if
				get(1), i64c(3), []byte{0x7e},
				get(0), get(2), i64c(1<<62-1), []byte{0x83}, get(2), i64c(62), []byte{0x88, 0xa7}, i32c(0), call(0),
				[]byte{0x7c}, set(1), br(1), end, end,
				get(1))},
		},
	}
	mod, err := Decode(m.bytes())
	if err != nil {
		t.Fatal(err)
	}
	// Two have the same place.
	names := []uint64{0x1000, 0x1040, 0x9000, 0x7fff_ffc0}
	for at := uint64(0x20000); len(names) < 5; at += 64 {
		if seatOf(at) == seatOf(names[0]) {
			names = append(names, at)
		}
	}
	parked, want := map[uint64]*Task{}, map[uint64]uint64{}
	rnd := rand.New(rand.NewPCG(1, 2))
	const rounds = 20000
	var inst *Instance
	var asked, turns int
	last, now := uint64(0), names[0]
	inst, err = Instantiate(mod, Options{Memory: make([]byte, pageSize), Switch: "switch", StackSize: 64 << 10, Import: func(_, name string, _ FuncType) HostFunc {
		switch name {
		case "switch":
			return func(task *Task, a []uint64) bool {
				asked++
				next := inst.Unpark(a[1])
				if next == nil {
					next = parked[a[1]]
					delete(parked, a[1])
				}
				if next == nil {
					t.Fatalf("%#x does not wait", a[1])
				}
				if rnd.IntN(4) == 0 || !inst.Park(a[0], task) {
					parked[a[0]] = task
				}
				task.Switch(next, a[0])
				return false
			}
		case "after":
			return func(task *Task, a []uint64) bool {
				name, x := a[0], a[1]
				if name != now {
					t.Fatalf("%#x runs instead of %#x", name, now)
				}
				if w, ok := want[name]; ok {
					if w = w*3 + last; w != x {
						t.Fatalf("turn %d: %#x has %#x, want %#x", turns, name, x, w)
					}
				} else if x != name {
					t.Fatalf("%#x begins with %#x", name, x)
				}
				want[name] = x
				if low := task.limit(); inst.ctx[ctxLimit] != low || inst.ctx[ctxTask] != task.id {
					t.Fatalf("task %d with the limit %#x, want %d and %#x", inst.ctx[ctxTask], inst.ctx[ctxLimit], task.id, low)
				}
				if turns++; turns == rounds {
					a[0] = 0
					return false
				}
				next := names[rnd.IntN(len(names))]
				for next == name {
					next = names[rnd.IntN(len(names))]
				}
				last, now = name, next
				a[0] = next
				if rnd.IntN(8) == 0 {
					a[0] |= 1 << 62 // for the host
				}
				return false
			}
		}
		return func(*Task, []uint64) bool { return false }
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	work, _ := inst.Func("work")
	for _, name := range names[1:] {
		task := inst.NewTask()
		if err := task.Go(work, name); err != nil {
			t.Fatal(err)
		}
		parked[name] = task
	}
	first := inst.NewTask()
	if err := first.Go(work, names[0]); err != nil {
		t.Fatal(err)
	}
	got, err := inst.Run(first)
	if err != nil || got != want[now] {
		t.Errorf("Run = %#x, %v, want %#x", got, err, want[now])
	}
	if turns != rounds || asked < rounds/8 || asked > rounds*3/4 {
		t.Errorf("%d turns, and the host asked for %d", turns, asked)
	}
	t.Logf("%d turns, %d through the host", turns, asked)

	// Inside a call the code does not switch, and a dropped task is gone.
	inst.Drop(first)
	if inst.tasks[first.id] != nil || inst.ctx[ctxSeats] == 0 {
		t.Error("a task stays, or no seats")
	}
}
