package cache

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"runtime"
	"strconv"
	"sync"
)

// Program is what names the running program in the cache: the Go build ID
// of its executable, which the go command derives from everything that
// went into it, with the processor's architecture and the operating
// system. It is "" if the executable has no build ID, as one built with
// -buildid= has not.
func Program() string { return program() }

var program = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	id := buildID(exe)
	if id == "" {
		return ""
	}
	return runtime.GOOS + "/" + runtime.GOARCH + " " + id
})

// buildID reads the Go build ID of the executable at path, as the go
// command writes it: an ELF note of type 4 and name Go in the first pages of
// a Linux executable, and a string with marks around it at the start of the
// code of a macOS or a Windows one.
func buildID(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 64<<10)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.ErrUnexpectedEOF {
		return ""
	}
	head = head[:n]
	if bytes.HasPrefix(head, []byte("\x7fELF")) {
		return elfBuildID(head)
	}
	const prefix, suffix = "\xff Go build ID: \"", "\"\n \xff"
	i := bytes.Index(head, []byte(prefix))
	if i < 0 {
		return ""
	}
	j := bytes.Index(head[i+len(prefix):], []byte(suffix))
	if j < 0 {
		return ""
	}
	id, err := strconv.Unquote(string(head[i+len(prefix)-1 : i+len(prefix)+j+1]))
	if err != nil {
		return ""
	}
	return id
}

// elfBuildID finds the note with the build ID in the first bytes of a
// little-endian ELF file: its name is 4 bytes, "Go" and two zeros, its type
// is 4, and the ID follows.
func elfBuildID(head []byte) string {
	note := []byte{4, 0, 0, 0}
	for at := 0; ; {
		i := bytes.Index(head[at:], note)
		if i < 0 {
			return ""
		}
		at += i
		if len(head) >= at+16 && binary.LittleEndian.Uint32(head[at+8:]) == 4 && string(head[at+12:at+16]) == "Go\x00\x00" {
			n := int(binary.LittleEndian.Uint32(head[at+4:]))
			if n > 0 && n <= 1024 && at+16+n <= len(head) {
				return string(head[at+16 : at+16+n])
			}
		}
		at++
	}
}
