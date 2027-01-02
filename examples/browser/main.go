// Browser serves a page that runs Linux on Roomette in the browser:
//
//	go run ./examples/browser
//
// and then open http://127.0.0.1:8080. The page is a small one over
// Roomette's SDK for web pages (package browser, served at roomette/): the
// browser's own WebAssembly engine runs the kernel, and the guest's code
// too, translated to WebAssembly where it is hot and on the interpreters
// compiled to WebAssembly where it is not. The kernel switches its tasks
// with JSPI, which Chrome and Edge have. Add ?jit=0 to the address for the
// interpreters alone, ?mem= for the guest's memory in MiB (256 if not
// given, or what -memory says; at most 3968, because the guest CPU keeps a
// copy of the memory in its own 4 GiB). x86-64 guests are offered
// x86-64-v3 there.
//
// The page boots the initramfs, which has no distro disk: it opens the
// base shell on the console, which the page shows and types into. With
// -files DIR, the initramfs has the files of DIR besides, at its root,
// such as programs to run (see bench.cjs).
//
// The guest has a disk that outlasts the page: a file of the browser's
// private file system (OPFS), which the base shell mounts at /data
// (?data=NAME for another, ?data=0 for none). An image that the user
// chooses, or that ?image= names, is a second, read-only disk.
//
// The guest's TCP ports are the browser's too: the page lists those that
// the guest's programs listen on, and shows one in a frame, or a window of
// its own, at /port/8080/ for port 8080. The SDK's service worker serves
// those addresses: it sends each request, over HTTP/1.1, as a stream to
// the worker that runs the guest, whose virtio-vsock device takes it to
// kwbox loopback in the guest, which connects it to the port of the
// guest's 127.0.0.1, as for the Go host's shared localhost
// (Config.Loopback). A page of the guest's has WebSockets too, from a
// script that the service worker puts into it; cookies do not go that way.
//
// With -dist DIR it serves nothing and writes the page and all it loads to
// DIR, for any server of static files; the SDK alone is DIR/roomette.
package main

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/browser"
)

//go:embed web
var web embed.FS

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "address to serve the page at")
	memory := flag.Int64("memory", 0, fmt.Sprintf("guest memory in MiB, from %d to %d, for a page address without ?mem= (0: the page's 256)", roomette.MinMemory>>20, browser.MostMemory))
	extra := flag.String("files", "", "a directory whose files the initramfs has besides, at its root")
	dist := flag.String("dist", "", "write the page and what it loads to this directory, and serve nothing")
	flag.Parse()
	if *memory != 0 && (*memory < roomette.MinMemory>>20 || *memory > browser.MostMemory) {
		log.Fatalf("memory of %d MiB: it must be from %d to %d", *memory, roomette.MinMemory>>20, browser.MostMemory)
	}
	files, err := site(*extra)
	if err != nil {
		log.Fatal(err)
	}
	if *dist != "" {
		for name, data := range files {
			path := filepath.Join(*dist, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				log.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o644); err != nil {
				log.Fatal(err)
			}
		}
		fmt.Printf("Roomette in the browser: %d files in %s\n", len(files), *dist)
		return
	}
	tags := map[string]string{}
	for name, data := range files {
		tags[name] = fmt.Sprintf(`"%x"`, sha256.Sum256(data))
	}
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		// The page reads its memory from its address.
		if q := r.URL.Query(); name == "" && *memory != 0 && !q.Has("mem") {
			q.Set("mem", strconv.FormatInt(*memory, 10))
			http.Redirect(w, r, "/?"+q.Encode(), http.StatusFound)
			return
		}
		// The guest's ports are the service worker's (roomette/sw.js): an
		// address of one reaches the server only where it does not run.
		if strings.HasPrefix(name, "port/") {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `<!doctype html><p style="font:14px ui-monospace,monospace">The guest's ports are served by the page's service worker: open <a href="/">Roomette</a> first, and then this again.`)
			return
		}
		if name == "" {
			name = "index.html"
		}
		b, ok := files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		// The files change with the program, not with the clock: a page
		// asks for each again, and gets it again if it is another. Chrome
		// keeps the code it compiled of a WebAssembly module with the
		// answer that the module came in, for the next visit: without a
		// tag each visit has an answer of its own, and compiles again.
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", tags[name])
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
	})
	l, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Roomette in the browser: http://%s/\n", l.Addr())
	log.Fatal(http.Serve(l, nil))
}

// site is the files of the page by their paths: its own (web), the SDK's
// and what the SDK loads (roomette/), and files.cpio, an archive of the
// files of extra for the initramfs, which is empty without any.
func site(extra string) (map[string][]byte, error) {
	files := map[string][]byte{}
	err := fs.WalkDir(web, "web", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files[strings.TrimPrefix(path, "web/")], err = web.ReadFile(path)
		return err
	})
	if err != nil {
		return nil, err
	}
	sdk, err := browser.Assets()
	if err != nil {
		return nil, err
	}
	for name, data := range sdk {
		files["roomette/"+name] = data
	}
	if files["files.cpio"], err = archive(extra); err != nil {
		return nil, err
	}
	return files, nil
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
