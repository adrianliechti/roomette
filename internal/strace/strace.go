//go:build arm64 || amd64

// Package strace prints the system calls of a guest's programs.
package strace

//go:generate go run ../../tools/sysnames

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adrianliechti/roomette/internal/mmu"
)

// A Tracer prints the system calls of the guest's programs as the host sees
// them, as strace(1) does: with ROOMETTE_DEBUG=strace=1 to standard error, or
// with another value to the file of that name. A program's system call
// leaves its code for the kernel (KW_EV_SYSCALL), and the kernel runs the
// task again when the call has returned: the line is printed then, with
// the result and the time the call took. The host does not know the
// processes' IDs, so a task is a number of its own: that of its register
// frame, which a task that begins after another ended may have again.
type Tracer struct {
	mu sync.Mutex
	// +checklocks:mu
	w   *bufio.Writer
	ram []byte
	// +checklocks:mu
	calls map[uint64]*traced // by register frame
	// +checklocks:mu
	tasks map[uint64]int // the number of each register frame
}

// A traced call is one that the kernel has, until the task runs again.
type traced struct {
	text string
	nr   uint64
	pc   uint64 // after the instruction that made the call
	x86  bool
	at   time.Time
}

// New is the Tracer that the setting strace asks for, or nil.
func New(to string, ram []byte) (*Tracer, error) {
	if to == "" {
		return nil, nil
	}
	var w io.Writer = os.Stderr
	if to != "1" {
		f, err := os.Create(to)
		if err != nil {
			return nil, fmt.Errorf("ROOMETTE_DEBUG=strace: %w", err)
		}
		w = f
	}
	return &Tracer{w: bufio.NewWriter(w), ram: ram, calls: map[uint64]*traced{}, tasks: map[uint64]int{}}, nil
}

// The general registers of a register frame, by offset: those of an
// AArch64 guest's (struct kw_regs) and of an x86-64 guest's (struct
// kw_x64_regs).
const (
	a64X0, a64X8, a64PC         = 0, 64, 256
	x64RAX, x64RIP, x64IsCompat = 0, 128, 180
)

// x64Args are the registers of an x86-64 system call's arguments, by their
// numbers in gpr: RDI, RSI, RDX, R10, R8 and R9.
var x64Args = [6]int{7, 6, 2, 10, 8, 9}

// Left is for a CPU whose guest code left for the kernel with an event.
func (t *Tracer) Left(cpu, regs uint64, x86 bool, event uint64) {
	if event != kwSyscall {
		return
	}
	r := t.ram[regs:]
	word := func(off int) uint64 { return binary.LittleEndian.Uint64(r[off:]) }
	var nr, pc uint64
	var args [6]uint64
	arch, name := "arm64", ""
	if x86 {
		arch, nr, pc = "x86-64", word(x64RAX), word(x64RIP)
		for i, g := range x64Args {
			args[i] = word(8 * g)
		}
		if binary.LittleEndian.Uint32(r[x64IsCompat:]) != 0 {
			arch = "i386"
		} else if nr < uint64(len(sysNamesX64)) {
			name = sysNamesX64[nr]
		}
	} else {
		nr, pc = word(a64X8), word(a64PC)
		for i := range args {
			args[i] = word(a64X0 + 8*i)
		}
		if nr < uint64(len(sysNamesArm64)) {
			name = sysNamesArm64[nr]
		}
	}
	if name == "" {
		name = "syscall_" + strconv.FormatUint(nr, 10)
	}

	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('(')
	strs := pathArgs[name]
	for i, a := range args[:argCount(name)] {
		if i > 0 {
			b.WriteString(", ")
		}
		if strs&(1<<i) != 0 {
			b.WriteString(t.str(cpu, a))
		} else if int64(a) < 0 && int64(a) > -4096 {
			b.WriteString(strconv.FormatInt(int64(a), 10))
		} else if a < 4096 {
			b.WriteString(strconv.FormatUint(a, 10))
		} else {
			b.WriteString("0x" + strconv.FormatUint(a, 16))
		}
	}
	b.WriteByte(')')

	t.mu.Lock()
	defer t.mu.Unlock()
	task := t.task(regs)
	if old := t.calls[regs]; old != nil {
		// The task made another call without running in between.
		t.print(task, old, "?")
	}
	c := &traced{text: arch + " " + b.String(), nr: nr, pc: pc, x86: x86, at: time.Now()}
	if name == "exit" || name == "exit_group" {
		t.print(task, c, "?")
		return
	}
	t.calls[regs] = c
}

// Resume is for a CPU that is about to run the task of a register frame:
// what the task called before has returned.
func (t *Tracer) Resume(regs uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.calls[regs]
	if c == nil {
		return
	}
	delete(t.calls, regs)
	r := t.ram[regs:]
	result, pc := binary.LittleEndian.Uint64(r[a64X0:]), binary.LittleEndian.Uint64(r[a64PC:])
	if c.x86 {
		result, pc = binary.LittleEndian.Uint64(r[x64RAX:]), binary.LittleEndian.Uint64(r[x64RIP:])
	}
	// The instruction that made the call: SVC's 4 bytes, SYSCALL's 2.
	size := uint64(4)
	if c.x86 {
		size = 2
	}
	switch {
	case pc == c.pc:
		t.print(t.task(regs), c, returned(result))
	case pc == c.pc-size:
		t.print(t.task(regs), c, "? (restarted)")
	case strings.Contains(c.text, " execve"):
		t.print(t.task(regs), c, "0")
	default:
		// The task goes on elsewhere: at a handler of a signal, or where
		// a signal interrupted it (rt_sigreturn).
		t.print(t.task(regs), c, "? (goes on at 0x"+strconv.FormatUint(pc, 16)+")")
	}
}

// task is the number of a register frame. The caller holds mu.
//
// +checklocks:t.mu
func (t *Tracer) task(regs uint64) int {
	n, ok := t.tasks[regs]
	if !ok {
		n = len(t.tasks) + 1
		t.tasks[regs] = n
	}
	return n
}

// print prints a call that returned. The caller holds mu.
//
// +checklocks:t.mu
func (t *Tracer) print(task int, c *traced, result string) {
	fmt.Fprintf(t.w, "[task %d] %s = %s <%.6f>\n", task, c.text, result, time.Since(c.at).Seconds())
	t.w.Flush()
}

// returned says what a call returned: a number, or the error of one from
// -4095 to -1.
func returned(v uint64) string {
	n := int64(v)
	if n < 0 && n > -4096 {
		if int(-n) < len(errnoNames) && errnoNames[-n] != "" {
			return "-1 " + errnoNames[-n]
		}
		return strconv.FormatInt(n, 10)
	}
	if n >= 0 && n < 1<<20 {
		return strconv.FormatInt(n, 10)
	}
	return "0x" + strconv.FormatUint(v, 16)
}

// str is the string that a program passed at a user address, quoted and
// cut short where it is long, or the address where it is not readable.
func (t *Tracer) str(cpu, va uint64) string {
	if va == 0 {
		return "NULL"
	}
	c := t.ram[cpu:]
	tables := mmu.Tables{RAM: t.ram, PhysBase: binary.LittleEndian.Uint64(c), PGD: binary.LittleEndian.Uint64(c[8:])}
	var s []byte
	for len(s) < 256 {
		ppn, ok := tables.Walk(va, mmu.V|mmu.U|mmu.R)
		if !ok {
			if len(s) == 0 {
				return "0x" + strconv.FormatUint(va, 16)
			}
			break
		}
		page := tables.PageBytes(ppn)[va&0xfff:]
		if i := strings.IndexByte(string(page), 0); i >= 0 {
			return strconv.Quote(string(append(s, page[:i]...)))
		}
		s = append(s, page...)
		va += uint64(len(page))
	}
	return strconv.Quote(string(s[:min(len(s), 256)])) + "..."
}

// kwSyscall is KW_EV_SYSCALL: guest code made a system call.
const kwSyscall = 1

// pathArgs has a bit for each argument of a call that is a string: a path,
// mostly.
var pathArgs = map[string]uint8{
	"openat": 1 << 1, "openat2": 1 << 1, "open": 1, "creat": 1,
	"execve": 1, "execveat": 1 << 1,
	"newfstatat": 1 << 1, "fstatat": 1 << 1, "statx": 1 << 1, "stat": 1, "lstat": 1, "statfs": 1,
	"faccessat": 1 << 1, "faccessat2": 1 << 1, "access": 1,
	"readlinkat": 1 << 1, "readlink": 1,
	"unlinkat": 1 << 1, "unlink": 1, "rmdir": 1,
	"mkdirat": 1 << 1, "mkdir": 1, "mknodat": 1 << 1, "mknod": 1,
	"chdir": 1, "chroot": 1, "truncate": 1,
	"fchmodat": 1 << 1, "fchmodat2": 1 << 1, "chmod": 1, "fchownat": 1 << 1, "chown": 1, "lchown": 1,
	"utimensat": 1 << 1,
	"symlinkat": 1 | 1<<2, "symlink": 1 | 1<<1,
	"linkat": 1<<1 | 1<<3, "link": 1 | 1<<1,
	"renameat": 1<<1 | 1<<3, "renameat2": 1<<1 | 1<<3, "rename": 1 | 1<<1,
	"mount": 1 | 1<<1 | 1<<2, "umount2": 1, "pivot_root": 1 | 1<<1,
	"setxattr": 1 | 1<<1, "lsetxattr": 1 | 1<<1, "getxattr": 1 | 1<<1, "lgetxattr": 1 | 1<<1,
	"fsetxattr": 1 << 1, "fgetxattr": 1 << 1, "listxattr": 1, "llistxattr": 1,
	"removexattr": 1 | 1<<1, "lremovexattr": 1 | 1<<1, "fremovexattr": 1 << 1,
	"memfd_create": 1, "sethostname": 1, "swapon": 1, "swapoff": 1, "acct": 1,
}

// argCount is how many arguments a call is printed with: as many as it
// has, for those that most programs make most often, and six for the
// others.
func argCount(name string) int {
	if n, ok := argCounts[name]; ok {
		return n
	}
	return 6
}

var argCounts = map[string]int{
	"getpid": 0, "getppid": 0, "gettid": 0, "getuid": 0, "geteuid": 0, "getgid": 0, "getegid": 0,
	"sched_yield": 0, "sync": 0, "setsid": 0, "getpgrp": 0, "fork": 0, "vfork": 0, "pause": 0,
	"rt_sigreturn": 0, "restart_syscall": 0,
	"close": 1, "exit": 1, "exit_group": 1, "brk": 1, "dup": 1, "chdir": 1, "fchdir": 1, "umask": 1,
	"uname": 1, "pipe": 1, "rmdir": 1, "unlink": 1, "set_tid_address": 1, "times": 1, "sysinfo": 1,
	"alarm": 1, "fsync": 1, "fdatasync": 1, "epoll_create1": 1, "syncfs": 1,
	"fstat": 2, "dup2": 2, "kill": 2, "tkill": 2, "fchmod": 2, "chmod": 2, "set_robust_list": 2,
	"clock_gettime": 2, "nanosleep": 2, "access": 2, "mkdir": 2, "sigaltstack": 2, "pipe2": 2,
	"munmap": 2, "getrlimit": 2, "setrlimit": 2, "listen": 2, "shutdown": 2, "statfs": 2, "fstatfs": 2,
	"read": 3, "write": 3, "lseek": 3, "ioctl": 3, "fcntl": 3, "dup3": 3, "mprotect": 3, "getdents64": 3,
	"readv": 3, "writev": 3, "faccessat": 3, "readlink": 3, "getrandom": 3, "open": 3, "mkdirat": 3,
	"unlinkat": 3, "fchmodat": 3, "connect": 3, "bind": 3, "accept": 3, "socket": 3, "madvise": 3,
	"execve": 3, "tgkill": 3, "readlinkat": 4,
	"openat": 4, "newfstatat": 4, "fstatat": 4, "wait4": 4, "pread64": 4, "pwrite64": 4,
	"rt_sigprocmask": 4, "rt_sigaction": 4, "clock_nanosleep": 4, "faccessat2": 4, "accept4": 4,
	"socketpair": 4, "prlimit64": 4, "renameat": 4, "linkat": 5, "renameat2": 5, "statx": 5,
}

// errnoNames are Linux's error numbers, which are the same on every
// architecture that the guests have.
var errnoNames = [...]string{
	1: "EPERM", 2: "ENOENT", 3: "ESRCH", 4: "EINTR", 5: "EIO", 6: "ENXIO", 7: "E2BIG", 8: "ENOEXEC", 9: "EBADF",
	10: "ECHILD", 11: "EAGAIN", 12: "ENOMEM", 13: "EACCES", 14: "EFAULT", 15: "ENOTBLK", 16: "EBUSY", 17: "EEXIST",
	18: "EXDEV", 19: "ENODEV", 20: "ENOTDIR", 21: "EISDIR", 22: "EINVAL", 23: "ENFILE", 24: "EMFILE", 25: "ENOTTY",
	26: "ETXTBSY", 27: "EFBIG", 28: "ENOSPC", 29: "ESPIPE", 30: "EROFS", 31: "EMLINK", 32: "EPIPE", 33: "EDOM",
	34: "ERANGE", 35: "EDEADLK", 36: "ENAMETOOLONG", 37: "ENOLCK", 38: "ENOSYS", 39: "ENOTEMPTY", 40: "ELOOP",
	42: "ENOMSG", 43: "EIDRM", 61: "ENODATA", 62: "ETIME", 71: "EPROTO", 75: "EOVERFLOW", 84: "EILSEQ",
	88: "ENOTSOCK", 89: "EDESTADDRREQ", 90: "EMSGSIZE", 91: "EPROTOTYPE", 92: "ENOPROTOOPT", 93: "EPROTONOSUPPORT",
	95: "EOPNOTSUPP", 97: "EAFNOSUPPORT", 98: "EADDRINUSE", 99: "EADDRNOTAVAIL", 100: "ENETDOWN", 101: "ENETUNREACH",
	103: "ECONNABORTED", 104: "ECONNRESET", 105: "ENOBUFS", 106: "EISCONN", 107: "ENOTCONN", 110: "ETIMEDOUT",
	111: "ECONNREFUSED", 113: "EHOSTUNREACH", 114: "EALREADY", 115: "EINPROGRESS", 116: "ESTALE", 122: "EDQUOT",
	125: "ECANCELED", 512: "ERESTARTSYS", 513: "ERESTARTNOINTR", 514: "ERESTARTNOHAND", 516: "ERESTART_RESTARTBLOCK",
}
