package roomette

import (
	"bytes"
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// An x86-64 program has what x86-64 gives it where the kernel follows
// x86-64 rather than arm64 (testdata/x86abi.c):
//   - the vsyscall page's calls run after the entry from user mode, and
//     seccomp sees them: a filter that denies gettimeofday denies it there
//     too, and one that traps getcpu traps it at the vsyscall address;
//   - pipe2 and fanotify_init take x86-64's open flags (O_DIRECT is arm64's
//     O_DIRECTORY, O_LARGEFILE arm64's O_NOFOLLOW), and fanotify's fdinfo
//     shows them so;
//   - an interrupted syscall restarts as on x86-64: a tracer at the signal's
//     stop sees rip after the syscall and -ERESTARTSYS, and where it moves
//     rip the handler returns to, with EINTR;
//   - ptrace refuses a selector that the task cannot load with EIO and
//     writes nothing then, struct user is 928 bytes, and NT_X86_XSTATE has
//     a component that XSTATE_BV leaves out initial;
//   - rt_sigreturn of a frame without FP state leaves the initial state, of
//     one with x87 and SSE alone the rest initial, and of one that is
//     shorter than the features that it names kills the task, as since
//     Linux 7.4;
//   - a core dump's NT_PRSTATUS is x86-64's, 336 bytes.
func TestAMD64ABI(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	elf, err := os.ReadFile("testdata/x86abi-amd64.elf")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"x86abi": elf, "init": []byte(`#!/bin/busybox sh
B=/bin/busybox
$B mount -t proc proc /proc
for c in vsyscall vseccomp pipe2 fanotify restart regs fpstate frame xstate; do /x86abi $c; echo "$c exit=$?"; done
$B mkdir -p /tmp
echo /tmp/core > /proc/sys/kernel/core_pattern
ulimit -c unlimited
/x86abi crash; echo "crash exit=$?"
/x86abi core /tmp/core
echo X86ABI-DONE
exec $B poweroff -f
`)}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var console bytes.Buffer
	err = Run(ctx, Config{Kernel: Bundle, Accelerator: testAccelerator, Console: &console, InitFiles: files})
	out := strings.ReplaceAll(console.String(), "\r", "")
	if err != nil || !strings.Contains(out, "X86ABI-DONE") {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, line := range []string{
		`vgettimeofday ret=0 sec=1 usec=1`,
		`vtime ret=1`,
		`vgetcpu ret=0 cpu=1 node=0`,
		// past user space, at no page, and into the page at no call
		`segv code=1 addr=800000000000 ip=ffffffffff600000`,
		`segv code=128 addr=0 ip=ffffffffff600800`,
		`segv code=128 addr=0 ip=ffffffffff600200`,
		`vsyscall exit=0`,
		`vgettimeofday ret=-1 sec=0`,
		`gettimeofday ret=-1`,
		`sigsys nr=309 addr=ffffffffff600800 arch=c000003e ip=[0-9a-f]+`,
		`vgetcpu ret=309 cpu=99`,
		`vseccomp exit=0`,
		`pipe2 ret=0 flags=4800 cloexec=1 read=2`,
		`fanotify_init flags=0 ok=1 event-flags:8000`,
		`fanotify_init flags=8000 ok=1 event-flags:8000`,
		`child read=1 handled=1\nrestart exit=3`,
		`child read=-4 handled=1\nnointr exit=3`,
		`nanosleep ret=0`,
		`tracer stopsig=10 rax=-512 orig_rax=0 after_syscall=1`,
		`moved rax=-4 handled=1\ntraced exit=7`,
		`badcs ret=-5 kept=1`,
		`badds ret=-5 kept=1`,
		`pokeds ret=0 ds=2b`,
		`peek off=904 ret=0 v=0`,
		`peek off=912 ret=0 v=0`,
		`peek off=920 ret=0 v=0`,
		`peek off=928 ret=-5 v=-1`,
		`poke dr7=0 dr4=-5 dr0=0 u912=-5`,
		`fpstate xmm0=0 mxcsr=1f80`,
		`frame compact ymm0=1111 ymm0=2222 ymm0=0 ymm0=0`,
		`frame short signal=11`,
		`frame noroom ymm0=1111 ymm0=2222 ymm0=0 ymm0=0`,
		`getxstate ret=0\nsetxstate ret=0\nxstate xmm0=0 fcw=37f mxcsr=9f80`,
		`crash exit=132`,
		`core machine=62 prstatus=336 cursig=4 regs=1 orig_rax=-1 rip=1 cs=33 ss=2b fpvalid=1 prfpreg=512`,
	} {
		if !regexp.MustCompile(`(?m)^` + line + `$`).MatchString(out) {
			t.Errorf("no line %s", line)
		}
	}
	if t.Failed() {
		t.Log(out)
	}
}
