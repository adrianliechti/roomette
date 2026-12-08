// Browser serves a page that runs Linux on Roomette in the browser:
//
//	go run ./examples/browser
//
// and then open http://127.0.0.1:8080. The browser's own WebAssembly engine
// runs the kernel (roomette.wasm), and the guest's code too: translated to
// WebAssembly where it is hot, on the interpreters compiled to WebAssembly
// (./cpu) where it is not. The kernel switches its tasks with JSPI, which
// Chrome and Edge have. Add ?jit=0 to the address for the interpreters
// alone, ?mem= for the guest's memory in MiB (256 if not given, or what
// -memory says; at most 3968, because the guest CPU keeps a copy of the
// memory in its own 4 GiB). x86-64 guests are offered x86-64-v3 there.
//
// The page boots the initramfs, which has no distro disk: it opens the
// base shell on the console, which the page shows and types into. With
// -files DIR, the initramfs has the files of DIR besides, at its root,
// such as programs to run (see bench.cjs).
//
// The guest's TCP ports are the browser's too: the page lists those that
// the guest's programs listen on, and shows one in a frame, or a window of
// its own, at /port/8080/ for port 8080. The page's service worker
// (web/sw.js) serves those addresses: it sends each request, over HTTP/1.1,
// as a stream to the worker that runs the guest, whose virtio-vsock device
// takes it to kwbox loopback in the guest, which connects it to the port
// of the guest's 127.0.0.1, as for the Go host's shared localhost
// (Config.Loopback). WebSockets and cookies do not go that way.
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
	extra := flag.String("files", "", "a directory whose files the initramfs has besides, at its root")
	flag.Parse()
	if *memory != 0 && (*memory < roomette.MinMemory>>20 || *memory > mostMemory) {
		log.Fatalf("memory of %d MiB: it must be from %d to %d", *memory, roomette.MinMemory>>20, mostMemory)
	}
	files, err := build()
	if err != nil {
		log.Fatal(err)
	}
	if files["files.cpio"], err = archive(*extra); err != nil {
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
		// The guest's ports are the service worker's (web/sw.js): an
		// address of one reaches the server only where it does not run.
		if strings.HasPrefix(name, "port/") {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `<!doctype html><p style="font:14px ui-monospace,monospace">The guest's ports are served by the page's service worker: open <a href="/">Roomette</a> first, and then this again.`)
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

// archive makes a cpio archive (newc) of the regular files of dir, which
// the worker puts after the kernel's initramfs; nothing if dir is "".
func archive(dir string) ([]byte, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	add := func(name string, data []byte, mode uint32) {
		fmt.Fprintf(&out, "070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x", 0, mode, 0, 0, 1, 0, len(data), 0, 0, 0, 0, len(name)+1, 0)
		out.WriteString(name + "\x00")
		out.Write(make([]byte, -out.Len()&3))
		out.Write(data)
		out.Write(make([]byte, -out.Len()&3))
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		add(e.Name(), data, 0100755)
	}
	add("TRAILER!!!", nil, 0)
	return out.Bytes(), nil
}
