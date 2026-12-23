package roomette

import (
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/x64"
)

// Static programs built for the levels the guest CPUs offer, x86-64-v3,
// x86-64-v4 and an AArch64 one with what Docker's Linux VM has on Apple
// silicon, print a hash of each feature area. Their outputs (*.out) are what
// real hardware printed: an AMD EPYC for v3, an Intel Xeon for v4, an Apple
// M4 for AArch64. One more, for AArch64 with SVE, checks itself and prints
// "ok" for each area. testdata/levels/README.md says how
// they were built and recorded.
var (
	//go:embed testdata/levels/v3.elf.gz
	levelsV3 []byte
	//go:embed testdata/levels/v3.out
	levelsV3Out string
	//go:embed testdata/levels/v4.elf.gz
	levelsV4 []byte
	//go:embed testdata/levels/v4.out
	levelsV4Out string
	//go:embed testdata/levels/arm.elf.gz
	levelsARM []byte
	//go:embed testdata/levels/arm.out
	levelsARMOut string
	//go:embed testdata/levels/sve.elf.gz
	levelsSVE []byte
	//go:embed testdata/levels/sve.out
	levelsSVEOut string
)

func TestCPULevels(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	unzip := func(b []byte) []byte {
		r, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	programs := map[string]struct {
		elf []byte
		out string
	}{
		"v3":  {levelsV3, levelsV3Out},
		"v4":  {levelsV4, levelsV4Out},
		"arm": {levelsARM, levelsARMOut},
		"sve": {levelsSVE, levelsSVEOut},
	}
	// A guest offered x86-64-v4 runs the v3 program too, which looks at
	// no more than v3 of what it is offered.
	for _, level := range [][]string{{"v3", "arm", "sve"}, {"v4", "v3", "arm"}} {
		init := "#!/bin/busybox sh\n/bin/busybox mount -t proc proc /proc\n"
		files := map[string][]byte{}
		want := ""
		for _, p := range level {
			init += "/" + p + "\necho \"@@ $?\"\n"
			files[p] = unzip(programs[p].elf)
			want += programs[p].out + "@@ 0\n"
		}
		files["init"] = []byte(init + "exec /bin/busybox poweroff -f\n")
		for _, mode := range []string{"translated", "interpreted"} {
			t.Run(level[0]+"/"+mode, func(t *testing.T) {
				offer(t, level[0] == "v4")
				if mode == "interpreted" {
					t.Setenv("ROOMETTE_DEBUG", "interpret=all")
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
				defer cancel()
				var console bytes.Buffer
				err := Run(ctx, Config{Kernel: Bundle, Accelerator: accel.None, Console: &console, InitFiles: files})
				var got strings.Builder
				for line := range strings.SplitSeq(strings.ReplaceAll(console.String(), "\r", ""), "\n") {
					// The programs' lines, without the kernel's log.
					if line != "" && !strings.HasPrefix(line, "[") {
						got.WriteString(line + "\n")
					}
				}
				if err != nil || got.String() != want {
					t.Fatalf("%v\ngot:\n%s\nwant (real hardware, and SVE's own checks):\n%s", err, got.String(), want)
				}
			})
		}
	}
}

// offer offers x86-64 guests x86-64-v4 or x86-64-v3 until the test ends,
// whichever the host would have them offered. Tests that call it may not
// run in parallel.
func offer(t *testing.T, v4 bool) {
	isa := x64.SupportedISA
	x64.SupportedISA &^= x64.V4ISA
	if v4 {
		x64.SupportedISA |= x64.V4ISA
	}
	t.Cleanup(func() { x64.SupportedISA = isa })
}
