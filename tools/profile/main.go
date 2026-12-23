// Profile shows where a program that runs Roomette spends its processor
// time: in which of the kernel's functions, in translated guest code, in
// the Go host or in the host's system calls. It runs the program with
// ROOMETTE_DEBUG=perfmap=1, which names the code that the process makes (the
// kernel's functions as kernel:NAME, translated blocks as arm64:ADDRESS and
// x86-64:ADDRESS), samples its threads with macOS's sample, and names each
// frame by that map. The compiled kernel keeps the frame pointers, so the
// samples have whole stacks through it.
//
//	go build -o /tmp/bench ./examples/bench
//	go run ./tools/profile -- /tmp/bench syscall pipe   # the program, not go run
//	go run ./tools/profile -pid 1234 -seconds 5         # one that runs already
//	go run ./tools/profile -top 60 -folded out.txt -- /tmp/bench mem
//
// It prints the share of the busy samples (those in which a thread did not
// wait) of each kind of code, the functions that were on top of the stack
// most often (self), and the kernel's functions that were on the stack most
// often (total, for what they called as well). With -folded it also writes
// the stacks as folded lines, frame;frame;frame count, which flame graph
// tools read (speedscope, inferno, flamegraph.pl). A -grep makes the lists
// only of the frames that contain it.
//
// On Linux, perf reads the map itself: perf record -g with the program run
// with ROOMETTE_DEBUG=perfmap=1, then perf report.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

func main() {
	pid := flag.Int("pid", 0, "a process to sample, instead of a program to run")
	seconds := flag.Int("seconds", 0, "how long to sample (0: until the program ends, or 10 s for -pid)")
	top := flag.Int("top", 40, "how many functions to list")
	folded := flag.String("folded", "", "a file to write the stacks to, as folded lines")
	keep := flag.String("keep", "", "a file to keep sample's own report in (and then the perf map is kept too)")
	grep := flag.String("grep", "", "list only the frames whose names contain this")
	flag.Parse()
	if runtime.GOOS != "darwin" {
		fail("profile uses macOS's sample; on Linux, run the program with ROOMETTE_DEBUG=perfmap=1 under perf record -g")
	}
	if (*pid == 0) == (flag.NArg() == 0) {
		fail("usage: profile [flags] -- program [args], or profile [flags] -pid PID")
	}
	report := *keep
	if report == "" {
		f, err := os.CreateTemp("", "profile-*.txt")
		if err != nil {
			fail(err.Error())
		}
		f.Close()
		report = f.Name()
		defer os.Remove(report)
	}
	p := *pid
	var cmd *exec.Cmd
	if p == 0 {
		cmd = exec.Command(flag.Arg(0), flag.Args()[1:]...)
		cmd.Env = append(os.Environ(), "ROOMETTE_DEBUG="+os.Getenv("ROOMETTE_DEBUG")+",perfmap=1")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			fail(err.Error())
		}
		p = cmd.Process.Pid
	} else if *seconds == 0 {
		*seconds = 10
	}
	duration := *seconds
	if duration == 0 {
		duration = 24 * 3600 // until the program ends: sample stops then
	}
	// sample takes a sample every millisecond of the threads' run time.
	sampler := exec.Command("/usr/bin/sample", strconv.Itoa(p), strconv.Itoa(duration), "1", "-mayDie", "-file", report)
	sampler.Stderr = os.Stderr
	if err := sampler.Start(); err != nil {
		fail(err.Error())
	}
	if cmd != nil {
		cmd.Wait()
		// sample sees the end of the process and writes its report.
	}
	if err := sampler.Wait(); err != nil {
		fail("sample: " + err.Error())
	}
	names, err := readMap(filepath.Join("/tmp", fmt.Sprintf("perf-%d.map", p)))
	if err != nil {
		fmt.Fprintln(os.Stderr, "profile: no perf map, so no names for compiled code (was ROOMETTE_DEBUG=perfmap=1 set?):", err)
	}
	stacks, err := readSample(report, names)
	if err != nil {
		fail(err.Error())
	}
	summarize(stacks, *top, *grep)
	if *folded != "" {
		if err := writeFolded(*folded, stacks); err != nil {
			fail(err.Error())
		}
	}
	if cmd != nil {
		if *keep == "" {
			os.Remove(filepath.Join("/tmp", fmt.Sprintf("perf-%d.map", p)))
		}
		if st, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && st.ExitStatus() > 0 {
			os.Exit(st.ExitStatus())
		}
	}
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "profile:", msg)
	os.Exit(1)
}

// A code is a range of the map: compiled code and its name.
type code struct {
	start, end uint64
	name       string
}

// readMap reads a perf map, whose lines are START SIZE NAME in hexadecimal.
// Of code that has had several names, the last one counts.
func readMap(path string) ([]code, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var codes []code
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.SplitN(s.Text(), " ", 3)
		if len(fields) != 3 {
			continue
		}
		start, err1 := strconv.ParseUint(fields[0], 16, 64)
		size, err2 := strconv.ParseUint(fields[1], 16, 64)
		if err1 == nil && err2 == nil {
			codes = append(codes, code{start, start + size, fields[2]})
		}
	}
	// Later names win: a stable sort keeps their order, and lookup takes
	// the last one that starts at or before an address.
	sort.SliceStable(codes, func(i, j int) bool { return codes[i].start < codes[j].start })
	return codes, s.Err()
}

func lookup(codes []code, addr uint64) string {
	i := sort.Search(len(codes), func(i int) bool { return codes[i].start > addr })
	for j := i - 1; j >= 0 && j >= i-8; j-- {
		if addr < codes[j].end {
			return codes[j].name
		}
	}
	return ""
}

// A stack is the frames of a sample, outermost first, and how many samples
// had it.
type stack struct {
	frames []string
	n      int
}

var (
	line    = regexp.MustCompile(`^([ +!:|]*?)(\d+) (.*)$`)
	unknown = regexp.MustCompile(`^\?\?\?  \(in <unknown binary>\)  \[0x([0-9a-f]+)`)
	known   = regexp.MustCompile(`^(.*?)  \(in ([^)]*)\)`)
)

// readSample reads the call graph of sample's report: a tree of frames,
// each with how many samples had it on the stack, indented by depth. What
// a frame has more of than its callees together is its own: the samples
// that stopped in it.
func readSample(path string, codes []code) ([]stack, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := string(b)
	at := strings.Index(text, "Call graph:\n")
	if at < 0 {
		return nil, fmt.Errorf("no call graph in sample's report %s", path)
	}
	type node struct {
		depth, n, below int
		name            string
	}
	var open []node
	var stacks []stack
	pop := func() {
		top := open[len(open)-1]
		open = open[:len(open)-1]
		if self := top.n - top.below; self > 0 {
			frames := make([]string, 0, len(open)+1)
			for _, f := range open {
				frames = append(frames, f.name)
			}
			stacks = append(stacks, stack{append(frames, top.name), self})
		}
	}
	for _, l := range strings.Split(text[at+len("Call graph:\n"):], "\n") {
		if strings.TrimSpace(l) == "" {
			break
		}
		m := line.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		depth := len(m[1])
		n, _ := strconv.Atoi(m[2])
		for len(open) > 0 && open[len(open)-1].depth >= depth {
			pop()
		}
		if len(open) > 0 {
			open[len(open)-1].below += n
		}
		open = append(open, node{depth: depth, n: n, name: frameName(m[3], codes, len(open) == 0)})
	}
	for len(open) > 0 {
		pop()
	}
	return stacks, nil
}

// frameName names a frame of the report: a thread by its kind, compiled
// code by the map, and other code by its symbol.
func frameName(f string, codes []code, thread bool) string {
	if thread {
		if strings.Contains(f, "com.apple.main-thread") {
			return "thread:main"
		}
		return "thread"
	}
	if m := unknown.FindStringSubmatch(f); m != nil {
		addr, _ := strconv.ParseUint(m[1], 16, 64)
		if name := lookup(codes, addr); name != "" {
			return name
		}
		return "?"
	}
	if m := known.FindStringSubmatch(f); m != nil {
		return m[1]
	}
	return f
}

// waits are where a thread that waits stops: its samples are not busy.
var waits = map[string]bool{
	"__psynch_cvwait": true, "__semwait_signal": true, "__ulock_wait": true, "__ulock_wait2": true,
	"kevent": true, "kevent64": true, "kevent_id": true, "mach_msg2_trap": true, "__workq_kernreturn": true,
	"__select": true, "__pselect": true, "poll": true, "__sigsuspend": true, "__psynch_mutexwait": true,
	"__wait4": true, "__sigwait": true,
	// A thread that has not started yet: sample may catch the program
	// before it runs.
	"_dyld_start": true,
}

// kind is the kind of code a frame is.
func kind(f string) string {
	switch {
	case strings.HasPrefix(f, "kernel:"):
		return "kernel (compiled Wasm)"
	case strings.HasPrefix(f, "arm64:"):
		return "translated arm64"
	case strings.HasPrefix(f, "x86-64:"):
		return "translated x86-64"
	case f == "?":
		return "unnamed code"
	case strings.HasPrefix(f, "__") || strings.HasPrefix(f, "_platform") || strings.HasPrefix(f, "mach_") || f == "read" || f == "write" || f == "pread" || f == "pwrite":
		return "host system calls and libraries"
	case strings.HasPrefix(f, "runtime."):
		return "Go runtime"
	}
	return "Go host"
}

func summarize(stacks []stack, top int, grep string) {
	busy, idle := 0, 0
	self := map[string]int{}
	total := map[string]int{}
	kinds := map[string]int{}
	for _, s := range stacks {
		leaf := s.frames[len(s.frames)-1]
		if waits[leaf] {
			idle += s.n
			continue
		}
		busy += s.n
		self[leaf] += s.n
		kinds[kind(leaf)] += s.n
		seen := map[string]bool{}
		for _, f := range s.frames {
			if !seen[f] {
				seen[f] = true
				total[f] += s.n
			}
		}
	}
	if busy == 0 {
		fmt.Println("no busy samples")
		return
	}
	pct := func(n int) float64 { return 100 * float64(n) / float64(busy) }
	fmt.Printf("\n%d busy samples (1 ms of a thread's run time each), %d waiting\n\n", busy, idle)
	for _, k := range sorted(kinds, len(kinds), "") {
		fmt.Printf("  %5.1f%%  %s\n", pct(kinds[k]), k)
	}
	fmt.Printf("\nself: on top of the stack\n")
	for _, f := range sorted(self, top, grep) {
		fmt.Printf("  %5.1f%%  %6d  %s\n", pct(self[f]), self[f], f)
	}
	kernel := map[string]int{}
	for f, n := range total {
		if strings.HasPrefix(f, "kernel:") {
			kernel[f] = n
		}
	}
	fmt.Printf("\ntotal: kernel functions on the stack\n")
	for _, f := range sorted(kernel, top, grep) {
		fmt.Printf("  %5.1f%%  %6d  %s\n", pct(kernel[f]), kernel[f], f)
	}
}

func sorted(m map[string]int, n int, grep string) []string {
	var keys []string
	for k := range m {
		if grep == "" || strings.Contains(k, grep) {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys[:min(n, len(keys))]
}

func writeFolded(path string, stacks []stack) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for _, s := range stacks {
		if waits[s.frames[len(s.frames)-1]] {
			continue
		}
		fmt.Fprintf(w, "%s %d\n", strings.Join(s.frames, ";"), s.n)
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
