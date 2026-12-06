// Browser serves a page that runs Linux on Roomette in the browser:
//
//	go run ./examples/browser
//
// and then open http://127.0.0.1:8080. The browser's own WebAssembly engine
// runs the kernel (roomette.wasm), and the guest's code too: translated to
// WebAssembly where it is hot, on the interpreters compiled to WebAssembly
// (./cpu) where it is not. The kernel switches its tasks with JSPI, which
// Chrome and Edge have. Add ?jit=0 to the address for the interpreters
// alone, and ?mem= for the guest's memory in MiB (256 if not given, or
// what -memory says; at most 3968, because the guest CPU keeps a copy of
// the memory in its own 4 GiB). ?sve=1 offers AArch64 guests SVE, as
// ROOMETTE_A64_SVE=1 does the Go host's: with a kernel that has SVE's
// patch, programs and the C library use it.
//
// The page boots the initramfs, which has no distro disk: it opens the
// base shell on the console, which the page shows and types into.
package main

import (
	"bytes"
	"embed"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/adrianliechti/roomette"
)

//go:embed web
var web embed.FS

// mostMemory is the most memory in MiB that the page gives a guest
// (MOST_MIB in web/worker.js): the kernel's 4 GiB less what the guest CPU,
// which keeps a copy of the memory in its own 4 GiB, needs for itself.
const mostMemory = roomette.Max32Memory>>20 - 128

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "address to serve the page at")
	memory := flag.Int64("memory", 0, fmt.Sprintf("guest memory in MiB, from %d to %d, for a page address without ?mem= (0: the page's 256)", roomette.MinMemory>>20, mostMemory))
	flag.Parse()
	if *memory != 0 && (*memory < roomette.MinMemory>>20 || *memory > mostMemory) {
		log.Fatalf("memory of %d MiB: it must be from %d to %d", *memory, roomette.MinMemory>>20, mostMemory)
	}
	files, err := build()
	if err != nil {
		log.Fatal(err)
	}
	static, _ := fs.Sub(web, "web")
	served := http.FileServer(http.FS(static))
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		// The page reads its memory from its address.
		if q := r.URL.Query(); name == "" && *memory != 0 && !q.Has("mem") {
			q.Set("mem", strconv.FormatInt(*memory, 10))
			http.Redirect(w, r, "/?"+q.Encode(), http.StatusFound)
			return
		}
		if strings.HasSuffix(name, ".wasm") {
			w.Header().Set("Content-Type", "application/wasm")
		}
		if b, ok := files[name]; ok {
			http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
			return
		}
		served.ServeHTTP(w, r)
	})
	l, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Roomette in the browser: http://%s/\n", l.Addr())
	log.Fatal(http.Serve(l, nil))
}

// build makes what the page loads besides its own files: the guest CPU
// (cpu.wasm), Go's loader for it (wasm_exec.js) and the kernel.
func build() (map[string][]byte, error) {
	dir, err := os.MkdirTemp("", "roomette-browser-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "cpu.wasm")
	cmd := exec.Command("go", "build", "-trimpath", "-o", out, "github.com/adrianliechti/roomette/examples/browser/cpu")
	cmd.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("build the guest CPU: %w", err)
	}
	cpu, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	root, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return nil, err
	}
	loader, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(root)), "lib", "wasm", "wasm_exec.js"))
	if err != nil {
		return nil, err
	}
	return map[string][]byte{"cpu.wasm": cpu, "wasm_exec.js": loader, "roomette.wasm": roomette.Bundle32}, nil
}
