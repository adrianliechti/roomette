// Bench times fixed workloads in the base initramfs: user code, programs
// that take turns, the kernel's memory paths, several programs at once and
// the block device. Each line of the result is one workload, timed on the
// host between two markers that the guest prints.
//
//	go run ./examples/bench
//	go run ./examples/bench cpu                  # only the workloads of one group
//	go run ./examples/bench loop sha256          # or those of these names
//	go run ./examples/bench -sync ordered disk   # with another Disk.Sync mode
//	go run ./examples/bench -busybox bb-amd64 cpu  # with another busybox
//	go run ./examples/bench -memory 512 cpu      # with 512 MiB of guest memory
//	go run ./examples/bench -kernel bundle/roomette32.wasm  # with another kernel
//	go run ./examples/bench -cpus 4 smp          # with four guest CPUs, the workloads of four programs
//
// The workloads run on the initramfs's busybox, an ARM64 program. With
// -busybox they run on a static busybox from the host instead, shell
// included: one for x86-64 times the bundle's other guest CPU.
//
// The disk workloads use two temporary files below os.TempDir. The memory
// workloads need more than 2 GiB of guest memory (-memory, 3 GiB if not
// given): the copy in tmpfs, which gets half of it, holds two files of
// 512 MiB.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/adrianliechti/roomette"
)

// A workload is a shell command run by busybox ash. MiB is the amount of
// data it moves, if a rate makes sense for it.
type workload struct {
	group, name string
	mib         int
	command     string
}

var workloads = []workload{
	// These workloads spend most of their time in guest user code.
	{"cpu", "loop", 0, `i=0; while [ $i -lt 300000 ]; do i=$((i+1)); done`},
	{"cpu", "sort", 0, `$B seq 100000 | $B sort -r > /dev/null`},
	{"cpu", "gzip", 0, `$B seq 250000 | $B gzip | $B gunzip > /dev/null`},
	{"cpu", "sha256", 20, `$B head -c 20971520 /dev/zero | $B sha256sum > /dev/null`},
	{"cpu", "spawn x300", 0, `i=0; while [ $i -lt 300 ]; do $B true; i=$((i+1)); done`},

	// Memory: the kernel clears, copies and maps pages.
	{"mem", "syscall x600k", 0, `$B dd if=/dev/zero of=/dev/null bs=1 count=300000 status=none`},
	{"mem", "zero", 4096, `$B dd if=/dev/zero of=/dev/null bs=1M count=4096 status=none`},
	{"mem", "fault x131k", 512, `$B dd if=/dev/zero of=/dev/null bs=512M count=1 status=none`},
	{"mem", "pipe", 1024, `$B dd if=/dev/zero bs=64k count=16384 status=none | $B cat > /dev/null`},
	{"mem", "tmpfs write", 512, `$B dd if=/dev/zero of=/tmp/f bs=1M count=512 status=none`},
	{"mem", "tmpfs read", 512, `$B dd if=/tmp/f of=/dev/null bs=1M status=none`},
	{"mem", "tmpfs copy", 512, `$B cp /tmp/f /tmp/g; $B rm /tmp/f /tmp/g`},

	// Two programs that take turns, through a pipe each way: every turn is
	// a switch of address space, after which the translators find what
	// they kept of the next program's pages and code, or find them again.
	{"switch", "ping-pong x20k", 0, `($B mkfifo /tmp/a /tmp/b
		(exec 3</tmp/a 4>/tmp/b; while read -r x <&3; do echo $x >&4; done) &
		exec 5>/tmp/a 6</tmp/b; i=0; while [ $i -lt 20000 ]; do echo $i >&5; read -r x <&6; i=$((i+1)); done
		exec 5>&-; wait; $B rm /tmp/a /tmp/b)`},

	// Four programs at once, whatever the CPUs: what -cpus gains.
	{"smp", "4x loop", 0, `for j in 1 2 3 4; do (i=0; while [ $i -lt 150000 ]; do i=$((i+1)); done) & done; wait`},
	{"smp", "4x sha256", 80, `for j in 1 2 3 4; do ($B head -c 20971520 /dev/zero | $B sha256sum > /dev/null) & done; wait`},
	{"smp", "4x gzip", 0, `for j in 1 2 3 4; do ($B seq 250000 | $B gzip | $B gunzip > /dev/null) & done; wait`},
	{"smp", "4x spawn x300", 0, `for j in 1 2 3 4; do (i=0; while [ $i -lt 300 ]; do $B true; i=$((i+1)); done) & done; wait`},
	{"smp", "4x pipe", 1024, `for j in 1 2 3 4; do ($B dd if=/dev/zero bs=64k count=4096 status=none | $B cat > /dev/null) & done; wait`},
	{"smp", "4x fault x33k", 512, `for j in 1 2 3 4; do $B dd if=/dev/zero of=/dev/null bs=128M count=1 status=none & done; wait`},
	{"smp", "4x tmpfs", 512, `for j in 1 2 3 4; do ($B dd if=/dev/zero of=/tmp/f$j bs=1M count=128 status=none; $B cat /tmp/f$j > /dev/null; $B rm /tmp/f$j) & done; wait`},

	// Disk: /dev/vda is a raw file, /dev/vdb the kernel's ext4 data disk.
	{"disk", "raw write", 512, `$B dd if=/dev/zero of=/dev/vda bs=1M count=512 conv=fsync status=none`},
	{"disk", "raw read", 512, `echo 3 > /proc/sys/vm/drop_caches; $B dd if=/dev/vda of=/dev/null bs=1M count=512 status=none`},
	{"disk", "direct 4k read x20k", 78, `$B dd if=/dev/vda of=/dev/null bs=4k count=20000 iflag=direct status=none`},
	{"disk", "direct 4k write x20k", 78, `$B dd if=/dev/zero of=/dev/vda bs=4k count=20000 oflag=direct status=none`},
	{"disk", "fsync x200", 0, `i=0; while [ $i -lt 200 ]; do $B dd if=/dev/zero of=/dev/vda bs=4k count=1 seek=$i conv=fsync status=none; i=$((i+1)); done`},
	{"disk", "ext4 write", 256, `$B dd if=/dev/zero of=/mnt/big bs=1M count=256 conv=fsync status=none`},
	{"disk", "ext4 read", 256, `echo 3 > /proc/sys/vm/drop_caches; $B dd if=/mnt/big of=/dev/null bs=1M status=none`},
	{"disk", "ext4 sha256", 256, `echo 3 > /proc/sys/vm/drop_caches; $B sha256sum /mnt/big > /dev/null`},
	{"disk", "ext4 copy", 256, `echo 3 > /proc/sys/vm/drop_caches; $B cp /mnt/big /mnt/copy; $B sync; $B rm /mnt/copy`},
	{"disk", "ext4 fsync x200", 0, `i=0; while [ $i -lt 200 ]; do echo data > /mnt/s$i; $B fsync /mnt/s$i; i=$((i+1)); done; $B rm /mnt/s*`},
	{"disk", "ext4 create x3000", 0, `$B mkdir /mnt/d; i=0; while [ $i -lt 3000 ]; do echo data > /mnt/d/f$i; i=$((i+1)); done; $B sync`},
	{"disk", "ext4 remove", 0, `$B rm -rf /mnt/d /mnt/big; $B sync`},
}

const prelude = `#!%[1]s sh
B=%[1]s
$B mount -t devtmpfs dev /dev
$B mount -t proc proc /proc
$B mount -t tmpfs tmp /tmp
$B mount -t ext4 /dev/vdb /mnt || echo "no data disk"
echo "@@ boot"
`

// selected says whether the arguments choose the workload: by its group or
// by its name, or all of them if there are none.
func selected(args []string, w workload) bool {
	return len(args) == 0 || slices.Contains(args, w.group) || slices.Contains(args, w.name)
}

func main() {
	modes := map[string]roomette.SyncMode{"full": roomette.SyncFull, "ordered": roomette.SyncOrdered, "none": roomette.SyncNone}
	name := flag.String("sync", "full", "what a guest flush does to the disks: full, ordered or none")
	busybox := flag.String("busybox", "", "a static Linux busybox to run the workloads on, instead of the initramfs's")
	memory := flag.Int64("memory", 0, fmt.Sprintf("guest memory in MiB, from %d to %d (0: %d)", roomette.MinMemory>>20, roomette.MaxMemory>>20, roomette.DefaultMemory>>20))
	path := flag.String("kernel", "", "a kernel bundle to boot, instead of the embedded one")
	cpus := flag.Int("cpus", 1, fmt.Sprintf("guest CPUs, from 1 to %d", roomette.MaxCPUs))
	flag.Parse()
	mode, ok := modes[*name]
	if !ok {
		log.Fatalf("unknown sync mode %q", *name)
	}
	kernel, err := roomette.KernelBytes(*path)
	if err != nil {
		log.Fatal(err)
	}
	if err := run(flag.Args(), kernel, mode, *busybox, *memory<<20, *cpus); err != nil {
		log.Fatal(err)
	}
}

func run(groups []string, kernel []byte, mode roomette.SyncMode, busybox string, memory int64, cpus int) error {
	files := map[string][]byte{}
	shell := "/bin/busybox"
	if busybox != "" {
		program, err := os.ReadFile(busybox)
		if err != nil {
			return err
		}
		// By a name that busybox takes for its own, not for an applet's.
		files["busybox-bench"], shell = program, "/busybox-bench"
	}
	var script strings.Builder
	fmt.Fprintf(&script, prelude, shell)
	for i, w := range workloads {
		if selected(groups, w) {
			fmt.Fprintf(&script, "echo '@@ start %d'\n%s\necho '@@ end %d'\n", i, w.command, i)
		}
	}
	script.WriteString("exec $B poweroff -f\n")

	dir, err := os.MkdirTemp("", "roomette-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	raw, err := disk(filepath.Join(dir, "raw"), 1<<30, nil)
	if err != nil {
		return err
	}
	defer raw.File.Close()
	raw.Sync = mode
	template, err := roomette.DataDiskTemplate(kernel)
	if err != nil {
		return err
	}
	data, err := disk(filepath.Join(dir, "data.ext4"), 4<<30, template)
	if err != nil {
		return err
	}
	defer data.File.Close()
	data.Sync = mode

	files["init"] = []byte(script.String())
	t := &timer{start: time.Now()}
	err = roomette.Run(context.Background(), roomette.Config{
		Kernel:    kernel,
		Console:   t,
		Disks:     []roomette.Disk{raw, data},
		InitFiles: files,
		Memory:    memory,
		CPUs:      cpus,
	})
	fmt.Printf("%-22s %8.3f s\n", "total", time.Since(t.start).Seconds())
	return err
}

func disk(path string, size int64, template []byte) (roomette.Disk, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return roomette.Disk{}, err
	}
	// Seed first, which makes the file sparse on Windows too.
	if template != nil {
		err = roomette.Seed(f, template)
	}
	if err == nil {
		err = f.Truncate(size)
	}
	if err != nil {
		f.Close()
		return roomette.Disk{}, err
	}
	return roomette.Disk{File: f, Size: size}, nil
}

// timer reads the guest console and prints the time between markers.
type timer struct {
	start, began time.Time
	line         []byte
}

func (t *timer) Write(p []byte) (int, error) {
	now := time.Now()
	t.line = append(t.line, p...)
	for {
		i := bytes.IndexByte(t.line, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := strings.TrimSpace(string(t.line[:i]))
		t.line = t.line[i+1:]
		var n int
		switch {
		case line == "@@ boot":
			fmt.Printf("%-22s %8.3f s\n", "boot", now.Sub(t.start).Seconds())
		case scan(line, "@@ start %d", &n):
			t.began = now
		case scan(line, "@@ end %d", &n):
			w, d := workloads[n], now.Sub(t.began).Seconds()
			if w.mib > 0 {
				fmt.Printf("%-22s %8.3f s %8.0f MiB/s\n", w.name, d, float64(w.mib)/d)
			} else {
				fmt.Printf("%-22s %8.3f s\n", w.name, d)
			}
		case line != "":
			// Anything else is an error message from the guest.
			fmt.Println("guest:", line)
		}
	}
}

func scan(line, format string, n *int) bool {
	_, err := fmt.Sscanf(line, format, n)
	return err == nil
}
