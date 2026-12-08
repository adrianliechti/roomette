// Package browser is Roomette in a web page: an SDK in JavaScript that
// boots the kernel in a worker of the page, with the browser's own
// WebAssembly engine for the kernel and for the guest's code. README.md
// describes it for a page.
//
// roomette.js is what a page imports. worker.js is the host, with the
// guest's devices in host/, and sw.js a service worker that serves the
// guest's TCP ports as addresses of the page's origin. Beside them a page
// needs three files that are built, not written: the kernel (Roomette's
// 32-bit bundle), the guest CPU (./cpu, compiled for js/wasm) and Go's
// loader for it. Assets is all of them.
package browser

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/adrianliechti/roomette"
)

//go:embed package.json roomette.js roomette.d.ts worker.js sw.js host/*.js
var files embed.FS

// MostMemory is the most memory in MiB that a guest of a page has
// (MOST_MIB in worker.js): the kernel's 4 GiB less what the guest CPU,
// which keeps a copy of the memory in its own 4 GiB, needs for itself.
const MostMemory = roomette.Max32Memory>>20 - 128

// Files is the SDK's own files, the JavaScript, by their paths: roomette.js,
// worker.js, sw.js, host/virtio.js and so on.
func Files() fs.FS { return files }

// Assets is every file that a page needs, by its path beside roomette.js:
// those of Files, and roomette.wasm (the kernel, roomette.Bundle32),
// cpu.wasm (the guest CPU) and wasm_exec.js (Go's loader for it).
//
// It compiles the guest CPU with the Go command, which must be there, and
// from a directory of a module that has Roomette.
func Assets() (map[string][]byte, error) {
	assets := map[string][]byte{"roomette.wasm": roomette.Bundle32}
	err := fs.WalkDir(files, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		assets[path], err = files.ReadFile(path)
		return err
	})
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "roomette-browser-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "cpu.wasm")
	cmd := exec.Command("go", "build", "-trimpath", "-o", out, "github.com/adrianliechti/roomette/browser/cpu")
	cmd.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("build the guest CPU: %w", err)
	}
	if assets["cpu.wasm"], err = os.ReadFile(out); err != nil {
		return nil, err
	}
	root, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return nil, err
	}
	loader := filepath.Join(strings.TrimSpace(string(root)), "lib", "wasm", "wasm_exec.js")
	if assets["wasm_exec.js"], err = os.ReadFile(loader); err != nil {
		return nil, err
	}
	return assets, nil
}
