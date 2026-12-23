//go:build arm64 || amd64

package roomette

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/accel"
)

// Both execution tiers run the same Linux ELF that produced the reference
// records on matching hardware. Each record holds GPR, flags, vector and memory.
func TestCPUConformance(t *testing.T) {
	for _, arch := range []string{"arm64", "amd64"} {
		t.Run(arch, func(t *testing.T) {
			base := filepath.Join("testdata", "cpu", arch)
			var index struct {
				Forms       []string
				Seeds       int
				RecordBytes int    `json:"record_bytes"`
				SHA256      string `json:"elf_sha256"`
			}
			read := func(suffix string) []byte {
				t.Helper()
				b, err := os.ReadFile(base + suffix)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			if err := json.Unmarshal(read(".json"), &index); err != nil {
				t.Fatal(err)
			}
			probe := read(".elf")
			if fmt.Sprintf("%x", sha256.Sum256(probe)) != index.SHA256 {
				t.Fatal("ELF differs from indexed probe")
			}
			z, err := gzip.NewReader(bytes.NewReader(read(".golden.gz")))
			if err != nil {
				t.Fatal(err)
			}
			want, err := io.ReadAll(z)
			z.Close()
			if err != nil || index.RecordBytes != 40 || index.Seeds == 0 || len(want) != len(index.Forms)*index.Seeds*index.RecordBytes {
				t.Fatalf("invalid hardware records: %d bytes, %v", len(want), err)
			}
			tiers := []string{"interpreter", "translation-enabled"}
			if arch == "amd64" {
				// The same records from a guest offered x86-64-v4, whose
				// tasks have the AVX-512 state as well.
				tiers = append(tiers, "x86-64-v4")
			}
			for _, tier := range tiers {
				t.Run(tier, func(t *testing.T) {
					offer(t, tier == "x86-64-v4")
					if tier == "interpreter" {
						t.Setenv("ROOMETTE_DEBUG", "interpret=all")
					} else {
						if !nativeAvailable() {
							t.Skip("executable memory unavailable")
						}
						t.Setenv("ROOMETTE_DEBUG", "")
					}
					const script = "#!/bin/busybox sh\n/probe >/records\ns=$?\necho CPU-RESULT-$s\n/bin/busybox base64 /records\necho CPU-END\nexec /bin/busybox poweroff -f\n"
					ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
					defer cancel()
					var console bytes.Buffer
					if err := Run(ctx, Config{Kernel: Bundle, Accelerator: accel.None, Console: &console, InitFiles: map[string][]byte{"init": []byte(script), "probe": probe}}); err != nil {
						t.Fatal(err)
					}
					out := strings.ReplaceAll(console.String(), "\r", "")
					_, encoded, ok := strings.Cut(out, "CPU-RESULT-0\n")
					if !ok {
						before, _, _ := strings.Cut(out, "CPU-RESULT-")
						t.Fatalf("probe failed: %s", before)
					}
					encoded, _, ok = strings.Cut(encoded, "CPU-END\n")
					if !ok {
						t.Fatal("incomplete probe output")
					}
					got, err := base64.StdEncoding.DecodeString(encoded)
					if err != nil || len(got) != len(want) {
						t.Fatalf("register records: got %d bytes, want %d: %v", len(got), len(want), err)
					}
					for i, name := range index.Forms {
						for sample := range index.Seeds {
							start := (i*index.Seeds + sample) * index.RecordBytes
							end := start + index.RecordBytes
							if !bytes.Equal(want[start:end], got[start:end]) {
								t.Errorf("%s seed %d:\n hardware %x\n roomette %x", name, sample, want[start:end], got[start:end])
								break
							}
						}
					}
					t.Logf("%d forms, %d hardware comparisons", len(index.Forms), len(index.Forms)*index.Seeds)
				})
			}
		})
	}
}
