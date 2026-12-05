package virtiofs

import (
	"archive/zip"
	"bytes"
	"io"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// Files of an fs.FS, as a guest's programs use them: by their attributes,
// their directories and links, and read at any offset.
func TestFromFS(t *testing.T) {
	when := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	text := strings.Repeat("0123456789", 1000)
	files := fstest.MapFS{
		"hello.txt":   {Data: []byte("hello\n"), Mode: 0o640, ModTime: when},
		"bin/tool":    {Data: []byte("#!/bin/sh\n"), Mode: 0o755},
		"plain":       {Data: []byte(text)},
		"link":        {Data: []byte("hello.txt"), Mode: fs.ModeSymlink},
		"sub/deep/in": {Data: []byte("x")},
	}

	// The same files in an archive, whose files read from start to end only.
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	for _, name := range []string{"hello.txt", "plain"} {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		f.Write(files[name].Data)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	zipped, err := zip.NewReader(bytes.NewReader(archive.Bytes()), int64(archive.Len()))
	if err != nil {
		t.Fatal(err)
	}

	for name, fsys := range map[string]FS{"map": FromFS(files), "zip": FromFS(zipped)} {
		t.Run(name, func(t *testing.T) {
			a, err := fsys.Stat("plain")
			if err != nil || a.Mode != ModeRegular|0o444 && name == "map" || a.Size != uint64(len(text)) {
				t.Fatalf("plain: %+v, %v", a, err)
			}
			f, err := fsys.Open("plain", ReadOnly)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			// Backwards, as a kernel that reads ahead may ask.
			for _, at := range []int64{9000, 4321, 0, 9995} {
				p := make([]byte, 100)
				n, err := f.ReadAt(p, at)
				want := text[at:min(int(at)+100, len(text))]
				if string(p[:n]) != want || err != nil && err != io.EOF || n < len(p) && err != io.EOF {
					t.Errorf("read of %d at %d: %d bytes, %v", len(p), at, n, err)
				}
			}
			if n, err := f.ReadAt(make([]byte, 8), int64(len(text))); n != 0 || err != io.EOF {
				t.Errorf("read at the end: %d, %v", n, err)
			}
			if a, err := f.(interface{ Stat() (Attr, error) }).Stat(); err != nil || a.Size != uint64(len(text)) {
				t.Errorf("the open file: %+v, %v", a, err)
			}

			// Nothing changes.
			if _, err := fsys.Open("plain", WriteOnly); errno(err) != EROFS {
				t.Errorf("open to write: %v", err)
			}
			if _, err := fsys.Open("plain", ReadOnly|Truncate); errno(err) != EROFS {
				t.Errorf("open that truncates: %v", err)
			}
			if _, err := fsys.Create("new", WriteOnly, 0o644, Owner{}); errno(err) != EROFS {
				t.Errorf("create: %v", err)
			}
			if err := fsys.Unlink("plain"); errno(err) != EROFS {
				t.Errorf("unlink: %v", err)
			}
			if _, err := f.WriteAt([]byte("x"), 0); errno(err) != EROFS {
				t.Errorf("write: %v", err)
			}
			if _, err := fsys.Stat("none"); errno(err) != ENOENT {
				t.Errorf("a file that is not there: %v", err)
			}
		})
	}

	fsys := FromFS(files)
	if a, err := fsys.Stat("hello.txt"); err != nil || a.Mode != ModeRegular|0o640 || a.Size != 6 || !a.Mtime.Equal(when) || a.UID != 0 {
		t.Errorf("hello.txt: %+v, %v", a, err)
	}
	if a, err := fsys.Stat("bin"); err != nil || a.Mode != ModeDir|0o555 {
		t.Errorf("bin: %+v, %v", a, err)
	}
	if a, err := fsys.Stat("."); err != nil || a.Mode&ModeType != ModeDir {
		t.Errorf("the root: %+v, %v", a, err)
	}
	if a, err := fsys.Stat("link"); err != nil || a.Mode&ModeType != ModeSymlink {
		t.Errorf("link: %+v, %v", a, err)
	}
	if target, err := fsys.Readlink("link"); err != nil || target != "hello.txt" {
		t.Errorf("the link leads to %q: %v", target, err)
	}
	entries, err := fsys.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]uint32{}
	for _, e := range entries {
		types[e.Name] = e.Mode
	}
	if len(types) != 5 || types["bin"] != ModeDir || types["sub"] != ModeDir || types["link"] != ModeSymlink || types["plain"] != ModeRegular {
		t.Errorf("the root's entries: %v", types)
	}
}
