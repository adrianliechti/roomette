package roomette

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/adrianliechti/roomette/virtiofs"
	"github.com/adrianliechti/roomette/vsock"
)

// A guest mounts a directory of the host and works in it as in any other:
// it reads what the host made, the host reads what it made, and each sees
// what the other does while the guest runs.
func TestGuestShares(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	t.Run("1 CPU", func(t *testing.T) { guestShares(t, 1, 0) })
	t.Run("4 CPUs", func(t *testing.T) { guestShares(t, 4, 0) })
	t.Run("4 CPUs, a second's timeout", func(t *testing.T) { guestShares(t, 4, time.Second) })
}

func guestShares(t *testing.T, cpus int, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	dir := t.TempDir()
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Error(err)
		}
		return string(data)
	}
	big := make([]byte, 16<<20+12345)
	random := rand.NewChaCha8([32]byte{1})
	random.Read(big)
	write("hello.txt", []byte("hello from the host\n"))
	write("big", big)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("sub/nested", []byte("nested\n"))
	if err := os.MkdirAll(filepath.Join(dir, "deep", "held"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("deep/held/inside", []byte("inside\n"))
	if err := os.Symlink("hello.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	home, err := virtiofs.NewDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	home.Owner = virtiofs.Owner{UID: 1000, GID: 1000}
	// The same files for a share that is not to be written.
	readonly := virtiofs.ReadOnlyFS(home)
	// Files that are not on a disk at all.
	memory := fstest.MapFS{
		"motd":         {Data: []byte("from the host's memory\n"), Mode: 0o644},
		"bin/hello":    {Data: []byte("#!/bin/busybox sh\necho \"ran from memory\"\n"), Mode: 0o755},
		"data/big":     {Data: big[:3<<20+77]},
		"data/current": {Data: []byte("big"), Mode: fs.ModeSymlink},
	}

	// The guest asks the host to change a file, and reads the change.
	sockets := vsock.New()
	defer sockets.Close()
	ln, err := sockets.Listen(1024)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadString('\n')
			os.WriteFile(filepath.Join(dir, "changed.txt"), []byte("the host wrote "+line), 0o644)
			os.Remove(filepath.Join(dir, "sub", "nested"))
			os.Rename(filepath.Join(dir, "deep"), filepath.Join(dir, "moved"))
			fmt.Fprintln(c, "done")
			c.Close()
		}
	}()

	var output bytes.Buffer
	init := `#!/bin/busybox sh
trap '/bin/busybox halt -f' EXIT
set -e
export PATH=/bin:/usr/bin
busybox mount -t proc proc /proc
busybox mount -t devtmpfs dev /dev
busybox mkdir -p /mnt /ro
busybox mount -t virtiofs home /mnt
busybox mount -t virtiofs readonly /ro
cd /mnt

# What the host made.
busybox cat hello.txt
echo "link: $(busybox readlink link) $(busybox cat link)"
echo "sub: $(busybox ls sub)"
echo "big: $(busybox sha256sum < big | busybox cut -d' ' -f1)"
echo "owner: $(busybox stat -c '%u:%g %a %s' hello.txt)"

# What the guest makes.
echo "from the guest" > made.txt
busybox mkdir -p tree/a/b
busybox dd if=/dev/urandom of=tree/random bs=1M count=8 2>/dev/null
echo "random: $(busybox sha256sum < tree/random | busybox cut -d' ' -f1)"
busybox cp big tree/copy
busybox mv made.txt tree/a/b/moved.txt
busybox ln tree/random tree/hard
busybox ln -s ../random tree/a/soft
echo "soft: $(busybox cmp tree/a/soft tree/hard && echo same)"
echo more >> hello.txt
echo "appended: $(busybox wc -l < hello.txt)"
busybox chmod 600 tree/a/b/moved.txt
busybox chown 5:6 tree/a/b/moved.txt
echo "changed: $(busybox stat -c '%u:%g %a' tree/a/b/moved.txt)"
busybox truncate -s 5 tree/a/b/moved.txt
echo "truncated: $(busybox cat tree/a/b/moved.txt)"
busybox rm tree/hard
busybox mkfifo tree/fifo
[ -p tree/fifo ] && echo "fifo: $(busybox ls -l tree | busybox grep -c '^p')"
(echo through > tree/fifo &)
echo "fifo read: $(busybox cat tree/fifo)"
busybox mv tree/a tree/z
echo "renamed: $(busybox stat -c '%u:%g' tree/z/b/moved.txt)" $(busybox ls tree/z)
busybox touch -d '2001-02-03 04:05:06' tree/z/b/moved.txt
echo "time: $(busybox stat -c '%Y' tree/z/b/moved.txt)"

# A file that is removed while it is open goes on.
echo kept > tree/tmp
exec 3< tree/tmp
busybox rm tree/tmp
echo "open: $(busybox cat <&3) $(busybox stat -L -c '%s' /proc/self/fd/3)"
exec 3<&-

# A directory of many files, read in parts.
busybox mkdir many
i=0; while [ $i -lt 300 ]; do echo $i > many/file-with-a-rather-long-name-$i; i=$((i+1)); done
echo "many: $(busybox ls many | busybox wc -l) $(busybox ls -a many | busybox wc -l)"
# More files than the server keeps open for a share that is only read, by
# several programs at once.
for i in 1 2 3 4; do (busybox cat /ro/many/* > tree/ro$i 2>&1 || echo failed >> tree/ro$i) & done
wait
echo "many read-only: $(busybox cat tree/ro? | busybox wc -l) $(busybox cat tree/ro? | busybox grep -cv '^[0-9]*$')"
busybox rm tree/ro?
busybox rm -r many
echo "gone: $(busybox ls | busybox grep -c many)"

# Programs run from the share, and several work in it at once.
busybox mkdir tree/bin
busybox cp /bin/busybox tree/bin/busybox
tree/bin/busybox echo "ran from the share"
for i in 1 2 3 4; do (busybox cp big tree/par$i && busybox sha256sum < tree/par$i > tree/sum$i) & done
wait
echo "parallel: $(busybox cat tree/sum1 tree/sum2 tree/sum3 tree/sum4 | busybox sort -u | busybox cut -d' ' -f1)"
busybox rm tree/par? tree/sum?
busybox df /mnt > /dev/null && echo "df: ok"

# What the host changes while the guest runs, among it the directory that
# a program works in: the program stays in it.
cd deep/held
busybox cat inside > /dev/null
kwbox vsock open 3=1024 -- busybox sh -c 'echo now >&3; busybox head -n1 <&3' > /dev/null
echo "held: $(busybox cat inside) $(busybox ls)"
cd /mnt
` + fmt.Sprintf("busybox sleep %s\n", fmt.Sprint(timeout.Seconds()*1.2)) + `
busybox cat changed.txt
echo "sub now: $(busybox ls sub | busybox wc -l)"
echo "moved: $(busybox ls moved) $(busybox ls | busybox grep -c '^deep$' || true)"

# A share that is not to be written.
busybox head -n1 /ro/hello.txt
(echo no > /ro/new) 2>/dev/null || echo "read-only: new"
(echo no >> /ro/hello.txt) 2>/dev/null || echo "read-only: append"
(echo no > /ro/hello.txt) 2>/dev/null || echo "read-only: truncate"
echo "read-only: still $(busybox head -n1 /ro/hello.txt)"
busybox rm /ro/hello.txt 2>/dev/null || echo "read-only: rm"

# Files of the host's memory.
busybox mkdir -p /mem
busybox mount -t virtiofs memory /mem
busybox cat /mem/motd
/mem/bin/hello
echo "memory: $(busybox ls /mem | busybox tr '\n' ' ')$(busybox readlink /mem/data/current) $(busybox stat -c '%u:%g %a' /mem/bin/hello)"
echo "memory big: $(busybox sha256sum < /mem/data/current | busybox cut -d' ' -f1)"
(echo no > /mem/motd) 2>/dev/null || echo "memory: read-only"
busybox umount /mem

# Mounted again, the share is as it was left.
busybox sync
cd /
busybox umount /mnt
busybox mount -t virtiofs home /mnt
echo "again: $(busybox cat /mnt/tree/z/b/moved.txt)"
busybox umount /mnt /ro
exec busybox poweroff -f
`
	err = Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Sockets: sockets, Console: &output, InitFiles: map[string][]byte{"init": []byte(init)},
		Shares: []Share{{Tag: "home", FS: home, Timeout: timeout}, {Tag: "readonly", FS: readonly, Timeout: timeout},
			{Tag: "memory", FS: virtiofs.FromFS(memory), Timeout: timeout}}})
	if err != nil {
		t.Fatalf("%v\n%s", err, output.String())
	}
	sum := func(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
	console := strings.ReplaceAll(output.String(), "\r\n", "\n")
	for _, want := range []string{
		"hello from the host\n",
		"link: hello.txt hello from the host\n",
		"sub: nested\n",
		"big: " + sum(big) + "\n",
		"owner: 1000:1000 644 20\n",
		"random: " + sum([]byte(read("tree/random"))) + "\n",
		"soft: same\n",
		"appended: 2\n",
		"changed: 5:6 600\n",
		"truncated: from \n",
		"fifo: 1\n",
		"fifo read: through\n",
		"renamed: 5:6 b soft\n",
		"time: 981173106\n",
		"open: kept 5\n",
		"many: 300 302\n",
		"many read-only: 1200 0\n",
		"gone: 0\n",
		"ran from the share\n",
		"parallel: " + sum(big) + "\n",
		"df: ok\n",
		"the host wrote now\n",
		"sub now: 0\n",
		"moved: held 0\n",
		"read-only: new\n",
		"read-only: append\n",
		"read-only: truncate\n",
		"read-only: still hello from the host\n",
		"read-only: rm\n",
		"from the host's memory\n",
		"ran from memory\n",
		"memory: bin data motd big 0:0 755\n",
		"memory big: " + sum(big[:3<<20+77]) + "\n",
		"memory: read-only\n",
		"again: from \n",
	} {
		if !strings.Contains(console, want) {
			t.Errorf("the guest's console lacks %q", want)
		}
	}
	// A share of a Linux or macOS host holds the directories that the
	// guest looks into (virtiofs/at.go), and a program stays in one that
	// the host moves. Elsewhere the program's directory is gone.
	if held := "held: inside inside\n"; (runtime.GOOS == "linux" || runtime.GOOS == "darwin") && !strings.Contains(console, held) {
		t.Errorf("the guest's console lacks %q", held)
	}
	// What the guest left for the host.
	if got := read("hello.txt"); got != "hello from the host\nmore\n" {
		t.Errorf("hello.txt is %q", got)
	}
	if got := read("tree/z/b/moved.txt"); got != "from " {
		t.Errorf("moved.txt is %q", got)
	}
	if got := read("tree/copy"); got != string(big) {
		t.Errorf("the guest's copy of big has %d bytes and is not big", len(got))
	}
	if target, err := os.Readlink(filepath.Join(dir, "tree/z/soft")); err != nil || target != filepath.FromSlash("../random") {
		t.Errorf("the guest's link leads to %q: %v", target, err)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "tree/fifo")); err != nil || !fi.Mode().IsRegular() || fi.Size() != 0 {
		t.Errorf("the guest's FIFO is not an empty file of the host: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "tree/z/b/moved.txt")); err != nil || fi.ModTime().Unix() != 981173106 ||
		runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("moved.txt: %v, %v", fi, err)
	}
	for _, name := range []string{"made.txt", "tree/hard", "tree/tmp", "tree/a", "many", "tree/par1", "new"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			t.Errorf("the host has %s still", name)
		}
	}
	if t.Failed() {
		t.Log(console)
	}
}

// What a share does beyond reading and writing (testdata/share.c), with and
// without a timeout: extended attributes, allocation and holes, copies
// that the host makes, and what a write takes from a privileged file. The
// host has what the guest did.
func TestGuestShareCalls(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	if runtime.GOOS != "linux" {
		t.Skip("the host's attributes, holes and allocations as Linux has them")
	}
	elf, err := os.ReadFile("testdata/share-arm64.elf")
	if err != nil {
		t.Fatal(err)
	}
	for _, timeout := range []time.Duration{0, time.Second} {
		dir := t.TempDir()
		big := make([]byte, 100<<20+12345)
		rand.NewChaCha8([32]byte{2}).Read(big)
		if err := os.WriteFile(filepath.Join(dir, "big"), big, 0o644); err != nil {
			t.Fatal(err)
		}
		home, err := virtiofs.NewDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		home.Owner = virtiofs.Owner{UID: 1000, GID: 1000}
		init := `#!/bin/busybox sh
/bin/busybox mount -t proc proc /proc
/bin/busybox mkdir -p /mnt
/bin/busybox mount -t virtiofs home /mnt
cd /mnt && /share || echo "FAILED: $?"
echo SHARE-DONE
exec /bin/busybox poweroff -f
`
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		var console bytes.Buffer
		err = Run(ctx, Config{Kernel: Bundle, Console: &console,
			InitFiles: map[string][]byte{"init": []byte(init), "share": elf},
			Shares:    []Share{{Tag: "home", FS: home, Timeout: timeout}}})
		cancel()
		home.Close()
		out := strings.ReplaceAll(console.String(), "\r", "")
		if err != nil || !strings.Contains(out, "share ok\n") || !strings.Contains(out, "SHARE-DONE") {
			t.Fatalf("timeout %v: %v\n%s", timeout, err, out)
		}
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "copied ") {
				t.Logf("timeout %v: %s", timeout, line)
			}
		}
		if copied, err := os.ReadFile(filepath.Join(dir, "copy")); err != nil || !bytes.Equal(copied, big) {
			t.Errorf("the host's copy: %v, %d bytes", err, len(copied))
		}
		for _, name := range []string{"s", "t", "o"} {
			if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
				t.Errorf("%s: %v %v", name, fi.Mode(), err)
			}
		}
		if fi, err := os.Stat(filepath.Join(dir, "a")); err != nil || fi.Size() != 1<<20 {
			t.Errorf("the allocated file: %v", err)
		}
		hostXattrs(t, dir)
		hostShareFiles(t, dir, out)
	}
}
