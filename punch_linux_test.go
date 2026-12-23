package roomette

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/hostfile"
)

// On Linux the host's file gives back the blocks of a discarded range.
func TestPunchHoleFreesBlocks(t *testing.T) {
	const size = 8 << 20
	f := tempDisk(t, bytes.Repeat([]byte{1}, size))
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	allocated := func() int64 {
		var st syscall.Stat_t
		if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
			t.Fatal(err)
		}
		return st.Blocks * 512
	}
	before := allocated()
	if err := hostfile.Punch(f, 1<<20, 4<<20); err == hostfile.ErrNoPunch {
		t.Skip("the file system of the temporary directory does not punch holes")
	} else if err != nil {
		t.Fatal(err)
	}
	if after := allocated(); before-after < 4<<20 {
		t.Fatalf("allocated %d bytes before and %d after", before, after)
	}
}

// The space that the guest frees on a data disk goes back to the host when
// the guest trims it, with one CPU and with several.
func TestGuestTrimFreesHostSpace(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the guest")
	}
	template, err := DataDiskTemplate(Bundle)
	if err != nil {
		t.Fatal(err)
	}
	for _, cpus := range []int{1, 2} {
		f, err := os.Create(filepath.Join(t.TempDir(), "data.ext4"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := f.Truncate(4 << 30); err != nil {
			t.Fatal(err)
		}
		if err := Seed(f, template); err != nil {
			t.Fatal(err)
		}
		allocated := func() int64 {
			var st syscall.Stat_t
			if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
				t.Fatal(err)
			}
			return st.Blocks * 512
		}
		boot := func(script string) string {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			var console bytes.Buffer
			init := "#!/bin/busybox sh\nB=/bin/busybox\n$B mount -t devtmpfs dev /dev\n$B mount -t proc proc /proc\n$B mount -t ext4 /dev/vda /mnt || $B halt -f\n" + script + "$B umount /mnt\nexec $B poweroff -f\n"
			err := Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Memory: 512 << 20, Console: &console, Disks: []Disk{{File: f, Size: 4 << 30}},
				InitFiles: map[string][]byte{"init": []byte(init)}})
			if err != nil {
				t.Fatalf("%d CPUs: %v\n%s", cpus, err, console.String())
			}
			return console.String()
		}
		empty := allocated()
		// A file to keep beside one to delete: the trim frees the one's
		// blocks and leaves the other's as they were.
		kept := boot("$B dd if=/dev/urandom of=/mnt/keep bs=1M count=16 status=none\n" +
			"$B dd if=/dev/urandom of=/mnt/f bs=1M count=128 conv=fsync status=none\n" +
			"echo \"keep $($B sha256sum /mnt/keep | $B cut -d' ' -f1)\"\n")
		written := allocated()
		out := boot("$B rm /mnt/f\n$B sync\n$B fstrim -v /mnt\n" +
			"$B umount /mnt\necho 3 > /proc/sys/vm/drop_caches\n$B mount -t ext4 /dev/vda /mnt\n" +
			"echo \"keep $($B sha256sum /mnt/keep | $B cut -d' ' -f1)\"\n")
		trimmed := allocated()
		sum := func(out string) string {
			for line := range strings.Lines(out) {
				if strings.HasPrefix(line, "keep ") {
					return strings.TrimSpace(line)
				}
			}
			return ""
		}
		if sum(kept) == "" || sum(kept) != sum(out) {
			t.Fatalf("%d CPUs: the kept file changed: %q before the trim, %q after\n%s", cpus, sum(kept), sum(out), out)
		}
		t.Logf("%d CPUs: %d MiB of the host's file allocated empty, %d with 128 MiB written, %d after the trim", cpus, empty>>20, written>>20, trimmed>>20)
		if written-empty < 136<<20 || written-trimmed < 120<<20 {
			t.Fatalf("%d CPUs: %d MiB allocated empty, %d with 128 MiB written, %d after the trim\n%s", cpus, empty>>20, written>>20, trimmed>>20, out)
		}
	}
}

// A seeded data disk takes the space of the template's blocks, not of
// what the file held.
func TestSeedIsSparse(t *testing.T) {
	template, err := DataDiskTemplate(Bundle)
	if err != nil {
		t.Fatal(err)
	}
	f := tempDisk(t, bytes.Repeat([]byte{1}, 64<<20))
	if err := Seed(f, template); err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	if allocated := st.Blocks * 512; allocated > 8<<20 {
		t.Fatalf("a seeded disk takes %d MiB", allocated>>20)
	}
}
