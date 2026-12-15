// Bench times fixed workloads in the base initramfs: user code, programs
// that take turns, the kernel's memory paths, several programs at once,
// pods of a container runtime, the block device, the network, random
// numbers, the memory that the host gets back, and vector code. Each line
// of the result is one workload, timed on the host between two markers that
// the guest prints.
//
//	go run ./examples/bench
//	go run ./examples/bench cpu                  # only the workloads of one group
//	go run ./examples/bench loop sha256          # or those of these names
//	go run ./examples/bench -sync ordered disk   # with another Disk.Sync mode
//	go run ./examples/bench -overlay disk        # with the disks overlays of the files
//	go run ./examples/bench -busybox bb-amd64 cpu  # with another busybox
//	go run ./examples/bench -memory 512 cpu      # with 512 MiB of guest memory
//	go run ./examples/bench -kernel bundle/roomette32.wasm  # with another kernel
//	go run ./examples/bench -cpus 4 smp          # with four guest CPUs, the workloads of four programs
//	go run ./examples/bench -cpus 16 pods        # with sixteen, the pods of a container runtime
//	go run ./examples/bench -simd DIR simd       # the programs that simd/build.sh made
//	go run ./examples/bench -repeat 20 mem       # each workload of mem 20 times, for a profile
//
// The workloads run on the initramfs's busybox, an ARM64 program. With
// -busybox they run on a static busybox from the host instead, shell
// included: one for x86-64 times the bundle's other guest CPU.
//
// The disk workloads use two temporary files below os.TempDir; with
// -overlay the guest writes to deltas over them instead. The memory
// workloads need more than 2 GiB of guest memory (-memory, 3 GiB if not
// given): the copy in tmpfs, which gets half of it, holds two files of
// 512 MiB. So do the reclaim workloads, which fill a gibibyte of the
// guest's page cache and print how much memory the host process has
// (Linux only) after each step. They run last: the memory that they give
// back, the host has to fault in again for whatever runs after them. The
// guest's page cache the host gets back only when its own memory runs
// short, which a bench does not arrange.
//
// The net workloads move data over TCP between the guest and a listener on
// the gateway (Network.Listen, and ListenAt for IPv6), and between the
// guest and a server on the host's loopback (127.0.0.1, which the guest
// reaches over IPv4 and IPv6). The simd group runs, for each program in
// the -simd directory, each of its workloads: see simd/simd.c.
package main

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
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
	{"mem", "tmpfs copy", 512, `$B cp /tmp/f /tmp/g && $B rm /tmp/f /tmp/g`},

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
	// The two programs of ping-pong on two CPUs, each held to its own by
	// a cpuset: each turn hands over to the other CPU, which sleeps until
	// it is woken, or looks for the turn while the host has a processor to
	// spare.
	{"smp", "2-CPU ping-pong x20k", 0, `($B mountpoint -q /sys || $B mount -t sysfs sys /sys
		$B mountpoint -q /sys/fs/cgroup || $B mount -t cgroup2 cgroup /sys/fs/cgroup
		echo +cpuset > /sys/fs/cgroup/cgroup.subtree_control
		for c in 0 1; do $B mkdir /sys/fs/cgroup/on$c; echo $c > /sys/fs/cgroup/on$c/cpuset.cpus; done
		$B mkfifo /tmp/a /tmp/b
		$B sh -c 'echo $$ > /sys/fs/cgroup/on1/cgroup.procs; exec 3</tmp/a 4>/tmp/b; while read -r x <&3; do echo $x >&4; done' &
		$B sh -c 'echo $$ > /sys/fs/cgroup/on0/cgroup.procs; exec 5>/tmp/a 6</tmp/b; i=0; while [ $i -lt 20000 ]; do echo $i >&5; read -r x <&6; i=$((i+1)); done'
		wait; $B rm /tmp/a /tmp/b; $B rmdir /sys/fs/cgroup/on0 /sys/fs/cgroup/on1)`},

	// Pods as a container runtime makes them: each a cgroup with the
	// memory and pids controllers, which holds a process in mount and
	// network namespaces of its own. Each pod takes per-CPU memory for the
	// cgroup's counters and the namespace's, so this is where the kernel
	// makes chunks of it: one block of every CPU's unit each.
	{"pods", "pods x200", 0, `$B mountpoint -q /sys || $B mount -t sysfs sys /sys
		$B mountpoint -q /sys/fs/cgroup || $B mount -t cgroup2 cgroup /sys/fs/cgroup
		echo "+memory +pids" > /sys/fs/cgroup/cgroup.subtree_control; $B mkdir /tmp/pods
		i=0; while [ $i -lt 200 ]; do i=$((i+1)); $B mkdir /sys/fs/cgroup/pod$i
			(echo 0 > /sys/fs/cgroup/pod$i/cgroup.procs && exec $B unshare -m -n $B sh -c "> /tmp/pods/$i; exec $B sleep 100000") &
		done
		t=0; while [ $($B ls /tmp/pods | $B wc -l) -lt 200 ]; do t=$((t+1)); if [ $t -gt 6000 ]; then echo "$($B ls /tmp/pods | $B wc -l) of 200 pods"; break; fi; $B usleep 10000; done`},
	{"pods", "pods remove", 0, `$B kill $($B cat /sys/fs/cgroup/pod*/cgroup.procs); wait; $B rmdir /sys/fs/cgroup/pod*; $B rm -r /tmp/pods`},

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

	// The network: @GW@ and @GW6@ are the gateway, @HOST@ and @HOST6@ the
	// host's loopback, over IPv4 and IPv6, and the ports are the host's
	// listeners (serve).
	{"net", "tcp gateway down", netMiB, `download @GW@ @GWDOWN@`},
	{"net", "tcp gateway up", netMiB, `upload @GW@ @GWUP@`},
	{"net", "tcp host down", netMiB, `download @HOST@ @HOSTDOWN@`},
	{"net", "tcp host up", netMiB, `upload @HOST@ @HOSTUP@`},
	{"net", "tcp6 gateway down", netMiB, `download @GW6@ @GW6DOWN@`},
	{"net", "tcp6 gateway up", netMiB, `upload @GW6@ @GW6UP@`},
	{"net", "tcp6 host down", netMiB, `download @HOST6@ @HOSTDOWN@`},
	{"net", "tcp6 host up", netMiB, `upload @HOST6@ @HOSTUP@`},
	{"net", "tcp connect x500", 0, `i=0; while [ $i -lt 500 ]; do $B nc @HOST@ @HOSTECHO@ < /dev/null > /dev/null || break; i=$((i+1)); done; [ "$i" -eq 500 ]`},
	// Four connections at once: what -cpus gains for the network, whose
	// device has a pair of queues for each CPU, of which each sends on its
	// own and the first receives all.
	{"net", "4x tcp gateway down", 4 * netMiB, `four download @GW@ @GWDOWN@`},
	{"net", "4x tcp gateway up", 4 * netMiB, `four upload @GW@ @GWUP@`},

	// Random numbers: the kernel's own, and the host's through virtio-rng
	// where the guest has it.
	{"rng", "urandom", 256, `$B dd if=/dev/urandom of=/dev/null bs=1M count=256 status=none`},
	{"rng", "hwrng", 4, `[ -e /dev/hwrng ] && $B dd if=/dev/hwrng of=/dev/null bs=4k count=1024 status=none || echo "no /dev/hwrng"`},

	// The host's memory: after a boot, after many programs, with a gibibyte
	// in the page cache, and after a gibibyte that the guest freed. The
	// disk stays open from the third on: the kernel drops the pages of a
	// disk that no program has open.
	{"reclaim", "rss boot", 0, `host rss`},
	// Many programs that come and go, and then a while with none: what
	// the translators keep of the address spaces that ran goes back.
	{"reclaim", "programs x2000, idle", 0, `i=0; while [ $i -lt 2000 ]; do $B true; i=$((i+1)); done; $B sleep 4; host rss`},
	{"reclaim", "page cache 1 GiB", 1024, `exec 9< /dev/vda; $B dd if=/dev/vda of=/dev/null bs=1M count=1024 status=none; host rss`},
	{"reclaim", "tmpfs 1 GiB freed", 0, `$B dd if=/dev/zero of=/tmp/r bs=1M count=1024 status=none; $B rm /tmp/r; $B sleep 4; host rss`},
}

// netMiB is how much each of the net workloads moves.
const netMiB = 1024

// simdWorkloads are the workloads of simd/simd.c.
var simdWorkloads = []string{"dot", "saxpy", "isum", "histogram", "matmul", "memcpy", "strlen", "memchr"}

const prelude = `#!%[1]s sh
B=%[1]s
$B mount -t devtmpfs dev /dev
$B mount -t proc proc /proc
$B mount -t tmpfs tmp /tmp
$B mount -t ext4 /dev/vdb /mnt || echo "no data disk"
# host asks the host to do something, and waits until it has.
host() { echo "@@ host $1"; read -r _; }
echo "@@ boot"
`

// netPrelude gives the guest its addresses, IPv6's where its kernel has
// IPv6.
const netPrelude = `$B ip link set lo up
if [ -d /proc/sys/net/ipv6/conf/eth0 ]; then
	echo 0 > /proc/sys/net/ipv6/conf/eth0/accept_dad
	echo 0 > /proc/sys/net/ipv6/conf/eth0/accept_ra
fi
$B ip link set eth0 up
$B ip addr add @GUEST@/24 dev eth0
$B ip route add default via @GW@
if [ -d /proc/sys/net/ipv6/conf/eth0 ]; then
	$B ip -6 addr add @GUEST6@/64 dev eth0
	$B ip -6 route add default via @GW6@
fi
download() {
	# nc executes the reader with the socket as stdin. Only dd's count
	# travels through a pipe, so there is no extra copy of the payload.
	$B nc "$1" "$2" -e "$B" sh -c '
		records=$("$0" dd of=/dev/null bs=1M iflag=fullblock 2>&1) || exit 1
		case "$records" in
			"@MIB@+0 records in
@MIB@+0 records out"*) exit 0 ;;
		esac
		exit 1
	' "$B" || { echo "download failed or did not receive @BYTES@ bytes"; return 1; }
}
upload() {
	# The newline ends the zero payload. The receiver acknowledges its
	# actual length, including when a transfer was short.
	$B nc "$1" "$2" -e "$B" sh -c '
		"$0" dd if=/dev/zero bs=1M count=@MIB@ status=none || exit 1
		echo
		IFS= read -r got && [ "$got" = "@BYTES@" ]
	' "$B" || { echo "upload failed or receiver did not acknowledge @BYTES@ bytes"; return 1; }
}
four() {
	pids=""; failed=0
	for j in 1 2 3 4; do "$@" & pids="$pids $!"; done
	for pid in $pids; do wait "$pid" || failed=1; done
	return "$failed"
}
`

// selected says whether the arguments choose the workload: by its group or
// by its name, or all of them if there are none.
func selected(args []string, w workload) bool {
	if len(args) == 0 {
		return true
	}
	if slices.Contains(args, w.group) || slices.Contains(args, w.name) {
		return true
	}
	// A simd workload by its program, such as amd64-v4.
	program, _, _ := strings.Cut(w.name, " ")
	return w.group == "simd" && slices.Contains(args, program)
}

func main() {
	modes := map[string]roomette.SyncMode{"full": roomette.SyncFull, "ordered": roomette.SyncOrdered, "none": roomette.SyncNone}
	name := flag.String("sync", "full", "what a guest flush does to the disks: full, ordered or none")
	busybox := flag.String("busybox", "", "a static Linux busybox to run the workloads on, instead of the initramfs's")
	memory := flag.Int64("memory", 0, fmt.Sprintf("guest memory in MiB, from %d to %d (0: %d)", roomette.MinMemory>>20, roomette.MaxMemory>>20, roomette.DefaultMemory>>20))
	path := flag.String("kernel", "", "a kernel bundle to boot, instead of the embedded one")
	cpus := flag.Int("cpus", 1, fmt.Sprintf("guest CPUs, from 1 to %d", roomette.MaxCPUs))
	simd := flag.String("simd", "", "a directory of the programs that simd/build.sh makes, for the simd group")
	overlay := flag.Bool("overlay", false, "make the disks overlays of their files, with deltas of their own")
	repeat := flag.Int("repeat", 1, "run the chosen workloads this many times, one round after another: for a profile (tools/profile) with more samples")
	flag.Parse()
	mode, ok := modes[*name]
	if !ok {
		log.Fatalf("unknown sync mode %q", *name)
	}
	kernel, err := roomette.KernelBytes(*path)
	if err != nil {
		log.Fatal(err)
	}
	if *repeat < 1 {
		log.Fatal("-repeat must be at least 1")
	}
	if err := run(flag.Args(), kernel, mode, *busybox, *simd, *memory<<20, *cpus, *overlay, *repeat); err != nil {
		log.Fatal(err)
	}
}

func run(groups []string, kernel []byte, mode roomette.SyncMode, busybox, simd string, memory int64, cpus int, overlay bool, repeat int) error {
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
	if simd != "" {
		programs, err := filepath.Glob(filepath.Join(simd, "simd-*"))
		if err != nil {
			return err
		}
		var more []workload
		for _, path := range programs {
			program, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			name := filepath.Base(path)
			files[name] = program
			// The program for x86-64-v4 fails where the guest is not
			// offered it: on a host without AVX-512.
			for _, w := range simdWorkloads {
				more = append(more, workload{"simd", strings.TrimPrefix(name, "simd-") + " " + w, 0,
					fmt.Sprintf("/%s %s > /dev/null || echo '%s %s failed'", name, w, name, w)})
			}
		}
		// Before the reclaim workloads, which run last.
		at := slices.IndexFunc(workloads, func(w workload) bool { return w.group == "reclaim" })
		workloads = slices.Insert(workloads, at, more...)
	}
	var chosen []int
	network := false
	for i, w := range workloads {
		if selected(groups, w) {
			if w.name == "2-CPU ping-pong x20k" && cpus < 2 {
				if slices.Contains(groups, w.name) {
					return fmt.Errorf("%s requires at least two guest CPUs (-cpus 2)", w.name)
				}
				fmt.Printf("%-22s   skipped (requires two guest CPUs)\n", w.name)
				continue
			}
			chosen = append(chosen, i)
			network = network || w.group == "net"
		}
	}
	chosen = slices.Repeat(chosen, repeat)

	var script strings.Builder
	fmt.Fprintf(&script, prelude, shell)
	vars := []string{"@MIB@", strconv.Itoa(netMiB), "@BYTES@", strconv.Itoa(netMiB << 20)}
	var n *roomette.Network
	if network {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var err error
		if n, err = roomette.NewNetwork(ctx); err != nil {
			return err
		}
		defer n.Close()
		ports, err := serve(ctx, n)
		if err != nil {
			return err
		}
		vars = append(vars, ports...)
		script.WriteString(netPrelude)
	}
	if len(chosen) == 0 {
		return fmt.Errorf("no workloads selected by %q", groups)
	}
	// A user may select a reader or cleanup workload on its own. Prepare
	// its input outside the timed interval unless an earlier workload did.
	prerequisites := map[string][]string{
		"tmpfs read": {"tmpfs write"}, "tmpfs copy": {"tmpfs write"},
		"raw read": {"raw write"}, "direct 4k read x20k": {"raw write"},
		"ext4 read": {"ext4 write"}, "ext4 sha256": {"ext4 write"}, "ext4 copy": {"ext4 write"},
		"ext4 remove": {"ext4 write", "ext4 create x3000"}, "pods remove": {"pods x200"},
	}
	prepared := make(map[string]bool)
	for _, i := range chosen {
		w := workloads[i]
		for _, req := range prerequisites[w.name] {
			if prepared[req] {
				continue
			}
			j := slices.IndexFunc(workloads, func(w workload) bool { return w.name == req })
			fmt.Fprintf(&script, "%s\nif [ $? -ne 0 ]; then echo 'setup failed for %s'; exec $B poweroff -f; fi\n", workloads[j].command, w.name)
			prepared[req] = true
		}
		fmt.Fprintf(&script, "echo '@@ start %d'\n%s\nstatus=$?\n[ \"$status\" -eq 0 ] || echo \"workload exited $status\"\necho '@@ end %d'\n", i, w.command, i)
		prepared[w.name] = true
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
	if overlay {
		for i, d := range []*roomette.Disk{&raw, &data} {
			delta, err := os.Create(filepath.Join(dir, fmt.Sprintf("delta%d", i)))
			if err != nil {
				return err
			}
			defer delta.Close()
			base := roomette.OverlayBase{Image: d.File, Size: d.Size, ID: d.File.Name()}
			o, err := roomette.NewOverlay(delta, base, d.Size)
			if err != nil {
				return err
			}
			*d = roomette.Disk{Overlay: o, Sync: mode}
		}
	}

	files["init"] = []byte(strings.NewReplacer(vars...).Replace(script.String()))
	input, answer := io.Pipe()
	t := &timer{start: time.Now(), answer: answer}
	err = roomette.Run(context.Background(), roomette.Config{
		Kernel:       kernel,
		Console:      t,
		ConsoleInput: input,
		Disks:        []roomette.Disk{raw, data},
		InitFiles:    files,
		Memory:       memory,
		CPUs:         cpus,
		Network:      n,
	})
	fmt.Printf("%-22s %8.3f s\n", "total", time.Since(t.start).Seconds())
	// A setup failure or early halt can end the guest before a workload's
	// markers. Give the CI converter a failure row for each missing result.
	for _, i := range chosen[min(t.completed, len(chosen)):] {
		fmt.Printf("%-22s   failed\n", workloads[i].name)
	}
	if err != nil {
		return err
	}
	if len(t.failures) > 0 {
		return fmt.Errorf("failed workloads: %s", strings.Join(t.failures, ", "))
	}
	if t.completed != len(chosen) {
		return fmt.Errorf("completed %d of %d workloads", t.completed, len(chosen))
	}
	return nil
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

// timer reads the guest console and prints the time between markers. It
// answers the guest's requests (host in the prelude) on answer.
type timer struct {
	start, began time.Time
	line         []byte
	answer       io.Writer
	// failed is that the guest printed something during the workload,
	// which is an error: the workloads print nothing else.
	failed    bool
	failures  []string
	completed int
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
			t.began, t.failed = now, false
		case strings.HasPrefix(line, "@@ host "):
			// The guest's CPU that wrote this may be needed for the
			// request: it is answered on a goroutine of its own.
			go func(request string) {
				fmt.Println(t.hostRequest(request))
				t.answer.Write([]byte("\n"))
			}(strings.TrimPrefix(line, "@@ host "))
		case scan(line, "@@ end %d", &n):
			t.completed++
			w, d := workloads[n], now.Sub(t.began).Seconds()
			if t.failed {
				t.failures = append(t.failures, w.name)
				fmt.Printf("%-22s   failed\n", w.name)
			} else if w.mib > 0 {
				fmt.Printf("%-22s %8.3f s %8.0f MiB/s\n", w.name, d, float64(w.mib)/d)
			} else {
				fmt.Printf("%-22s %8.3f s\n", w.name, d)
			}
		case line != "":
			// Anything else is an error message from the guest.
			fmt.Println("guest:", line)
			t.failed = true
		}
	}
}

func scan(line, format string, n *int) bool {
	_, err := fmt.Sscanf(line, format, n)
	return err == nil
}

// hostRequest does what the guest asked the host for, and says what came
// of it.
func (t *timer) hostRequest(request string) string {
	switch request {
	case "rss":
		return fmt.Sprintf("  %-20s %10s", "host memory", rss())
	}
	return "unknown host request " + request
}

// rss is how much memory the process has, from the kernel's count of its
// resident pages, on Linux.
func rss() string {
	statm, err := os.ReadFile("/proc/self/statm")
	if runtime.GOOS != "linux" || err != nil {
		return "n/a"
	}
	fields := strings.Fields(string(statm))
	if len(fields) < 2 {
		return "n/a"
	}
	pages, _ := strconv.ParseInt(fields[1], 10, 64)
	return fmt.Sprintf("%d MiB", pages*int64(os.Getpagesize())>>20)
}

// serve starts the host's ends of the net workloads: two listeners on the
// gateway and three servers on the host's loopback, which send or take
// netMiB each or close at once. It returns their ports and the addresses
// as replacements for the workloads' commands.
func serve(ctx context.Context, n *roomette.Network) ([]string, error) {
	var vars []string
	listen := func(name string, ln net.Listener, err error, handle func(net.Conn)) error {
		if err != nil {
			return err
		}
		context.AfterFunc(ctx, func() { ln.Close() })
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		vars = append(vars, name, port)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					handle(c)
				}()
			}
		}()
		return nil
	}
	send := func(c net.Conn) {
		buf := make([]byte, 1<<20)
		for range netMiB {
			if _, err := c.Write(buf); err != nil {
				return
			}
		}
	}
	take := func(c net.Conn) {
		r := bufio.NewReaderSize(c, 64<<10)
		var n int64
		for {
			data, err := r.ReadSlice('\n')
			n += int64(len(data))
			if err == nil {
				fmt.Fprintln(c, n-1) // exclude the terminator
				return
			}
			if err != bufio.ErrBufferFull {
				return
			}
		}
	}
	closeAt := func(net.Conn) {}
	for _, l := range []struct {
		name   string
		port   uint16
		handle func(net.Conn)
	}{{"@GWDOWN@", 9000, send}, {"@GWUP@", 9001, take}} {
		ln, err := n.Listen(l.port)
		if err := listen(l.name, ln, err, l.handle); err != nil {
			return nil, err
		}
		ln, err = n.ListenAt(roomette.GatewayIPv6, l.port)
		if err := listen(strings.Replace(l.name, "@GW", "@GW6", 1), ln, err, l.handle); err != nil {
			return nil, err
		}
	}
	for _, l := range []struct {
		name   string
		handle func(net.Conn)
	}{{"@HOSTDOWN@", send}, {"@HOSTUP@", take}, {"@HOSTECHO@", closeAt}} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err := listen(l.name, ln, err, l.handle); err != nil {
			return nil, err
		}
	}
	return append(vars, "@GW@", roomette.GatewayIP, "@HOST@", roomette.HostIP, "@GUEST@", roomette.GuestIP,
		"@GW6@", roomette.GatewayIPv6, "@HOST6@", roomette.HostIPv6, "@GUEST6@", roomette.GuestIPv6), nil
}
