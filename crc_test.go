package roomette

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/kernel"
)

// The standard check value of CRC-32C is the CRC of "123456789" with both
// inversions; the kernel's crc32c has neither.
func TestCRC32C(t *testing.T) {
	if got := ^crc32c(^uint32(0), []byte("123456789")); got != 0xe3069283 {
		t.Fatalf("crc32c: %#x", got)
	}
}

// A CRC computed in two parts is the CRC of the whole, wherever it is split.
func TestCRC32CSplit(t *testing.T) {
	data := bytes.Repeat([]byte("roomette"), 2*crcHostBytes/8)
	want := crc32c(0, data)
	for i := range data {
		if got := crc32c(crc32c(0, data[:i]), data[i:]); got != want {
			t.Fatalf("split at %d: %#x, want %#x", i, got, want)
		}
	}
}

// The bundled kernel has the crc32c that Run answers for.
func TestCRC32CExport(t *testing.T) {
	mod, err := kernel.Decode(Bundle)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := mod.Exports[crcExport]
	if !ok || e.Kind != kernel.KindFunc || !crcType(mod.Types[mod.Funcs[e.Index]]) {
		t.Fatal("the bundled kernel has no crc32c of the expected type")
	}
}

// ext4 checks the CRC32C of its metadata, some of it computed when the data
// disk template was made, so a host that computed another CRC than the
// kernel could not mount the disk, or read back what it wrote.
func TestChecksums(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	template, err := DataDiskTemplate(Bundle)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "data.ext4"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = f.Truncate(4 << 30); err == nil {
		err = Seed(f, template)
	}
	if err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/busybox sh
B=/bin/busybox
$B mount -t devtmpfs dev /dev
$B mount -t ext4 /dev/vda /mnt || echo MOUNT-FAILED
$B mkdir /mnt/d
i=0; while [ $i -lt 200 ]; do $B head -c 5000 /dev/zero > /mnt/d/f$i; i=$((i+1)); done
$B sync
$B umount /mnt
$B mount -t ext4 /dev/vda /mnt || echo REMOUNT-FAILED
echo "files: $($B ls /mnt/d | $B wc -l)"
$B umount /mnt
$B dmesg | $B grep -i -E "checksum|csum|EXT4-fs error|JBD2.*error" && echo CHECKSUM-ERRORS
exec $B poweroff -f
`
	var console bytes.Buffer
	err = Run(ctx, Config{Kernel: Bundle, Console: &console, Disks: []Disk{{File: f, Size: 4 << 30}}, InitFiles: map[string][]byte{"init": []byte(script)}})
	out := console.String()
	if err != nil || !strings.Contains(out, "files: 200") || strings.Contains(out, "FAILED") || strings.Contains(out, "CHECKSUM-ERRORS") {
		t.Fatalf("ext4 with host checksums: %v\n%s", err, out)
	}
}
