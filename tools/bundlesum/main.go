// Bundlesum writes bundle/roomette.sum: for each kernel of the bundle, its
// file's name, its size and the hash that the code cache keeps the kernel's
// compiled code by (kernel.Sum), so that Run need not compute it at every
// start. tools/kernel/build.sh runs it after a build, and so does
//
//	go generate .   # in the module's root, after the bundle changed
package main

import (
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/adrianliechti/roomette/internal/kernel"
)

func main() {
	if len(os.Args) < 3 {
		log.Fatal("usage: bundlesum <out> <kernel>...")
	}
	var b strings.Builder
	for _, path := range os.Args[2:] {
		raw, err := os.ReadFile(path)
		if err != nil {
			log.Fatal(err)
		}
		sum := kernel.Sum(raw)
		fmt.Fprintf(&b, "%s %d %s\n", filepath.Base(path), len(raw), hex.EncodeToString(sum[:]))
	}
	if err := os.WriteFile(os.Args[1], []byte(b.String()), 0o644); err != nil {
		log.Fatal(err)
	}
}
