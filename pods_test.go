package roomette

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Pods while the page cache fills the guest's memory: each one a memory
// cgroup that holds a process in mount and network namespaces of its own,
// as a container runtime makes them, while a reader keeps the page cache of
// a file larger than the guest's memory full. With several CPUs each
// percpu chunk is one block of every CPU's unit, made under the percpu
// allocator's lock where no reclaim can run: once the page cache had taken
// every free block of that order, mkdir of a cgroup, fork and unshare
// failed with ENOMEM: with 16 CPUs from about 100 pods on, with 8 at times
// from about 500. The kernel now takes such a block outside that lock from
// a range it empties (alloc_contig_pages()), and keeps one made ahead.
func TestGuestPodsUnderPageCache(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	pods := 600
	if s := os.Getenv("ROOMETTE_PODS"); s != "" {
		pods, _ = strconv.Atoi(s)
	}
	template, err := DataDiskTemplate(Bundle)
	if err != nil {
		t.Fatal(err)
	}
	const memory = 1 << 30
	script := fmt.Sprintf(`#!/bin/busybox sh
B=/bin/busybox
$B mount -t proc proc /proc
$B mount -t devtmpfs dev /dev
$B mount -t sysfs sys /sys
$B mount -t cgroup2 none /sys/fs/cgroup
echo "+memory +pids" > /sys/fs/cgroup/cgroup.subtree_control
$B mount -t ext4 /dev/vda /mnt
# Twice the guest's memory.
$B dd if=/dev/zero of=/mnt/big bs=1M count=%d status=none
(while :; do $B dd if=/mnt/big of=/dev/null bs=1M status=none; done) &
# Until the page cache has the free memory.
while [ $($B awk '/^MemFree:/ {print $2}' /proc/meminfo) -gt 65536 ]; do $B sleep 0.2; done
echo FILLED $($B grep -E '^(MemFree|Cached):' /proc/meminfo | $B tr -s ' \n' ' ')
start=$($B date +%%s)
i=0; mkdirs=0
while [ $i -lt %d ]; do
	i=$((i+1))
	$B mkdir /sys/fs/cgroup/p$i || { mkdirs=$((mkdirs+1)); continue; }
	(echo 0 > /sys/fs/cgroup/p$i/cgroup.procs && exec $B unshare -m -n $B sleep 100000) &
done
$B sleep 2
made=$(for f in /sys/fs/cgroup/p*/cgroup.events; do $B grep -x 'populated 1' $f; done | $B wc -l)
echo PODS made=$made mkdir-failed=$mkdirs seconds=$(($($B date +%%s)-start))
$B grep -E '^(MemFree|Cached|Percpu):' /proc/meminfo | $B tr -s ' \n' ' '; echo
exec $B poweroff -f
`, 2*memory>>20, pods)
	for _, cpus := range []int{8, MaxCPUs} {
		t.Run(fmt.Sprintf("%d CPUs", cpus), func(t *testing.T) {
			disk, err := os.Create(filepath.Join(t.TempDir(), "disk"))
			if err != nil {
				t.Fatal(err)
			}
			defer disk.Close()
			if err := Seed(disk, template); err != nil {
				t.Fatal(err)
			}
			st, err := disk.Stat()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
			defer cancel()
			var console bytes.Buffer
			err = Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Memory: memory, Console: &console,
				Disks:     []Disk{{File: disk, Size: st.Size()}},
				InitFiles: map[string][]byte{"init": []byte(script)}})
			out := strings.ReplaceAll(console.String(), "\r", "")
			m := regexp.MustCompile(`PODS made=(\d+) mkdir-failed=(\d+) seconds=(\d+)`).FindStringSubmatch(out)
			if err != nil || m == nil {
				t.Fatalf("%v\n%s", err, out)
			}
			t.Logf("%s", m[0])
			if m[1] != strconv.Itoa(pods) {
				t.Errorf("%s of %d pods\n%s", m[1], pods, out)
			}
		})
	}
}
