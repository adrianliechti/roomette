// Command zdisk compresses a disk image for package zdisk, which gives a
// guest the image's bytes from the compressed file:
//
//	zdisk debian.erofs debian.erofs.zst
//	zdisk -frame 1024 guest.erofs guest.erofs.zst
//
// The result is a Zstandard stream in the seekable format; zstd -d gives
// the image back. Larger frames make it smaller, and reads that are far
// apart slower: a read decompresses the frames that it touches.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/adrianliechti/roomette/zdisk"
)

func main() {
	frame := flag.Int("frame", zdisk.DefaultFrame>>10, "how much of the image a frame holds, in KiB")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: zdisk [-frame KiB] IMAGE COMPRESSED")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 2 || *frame <= 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := compress(flag.Arg(0), flag.Arg(1), *frame<<10); err != nil {
		fmt.Fprintln(os.Stderr, "zdisk:", err)
		os.Exit(1)
	}
}

// compress writes the compressed form of the image at from to the file at
// to, which is there only when all of it is.
func compress(from, to string, frame int) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(to), filepath.Base(to)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	w := bufio.NewWriterSize(out, 1<<20)
	if err := zdisk.Compress(w, bufio.NewReaderSize(in, 1<<20), frame); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if err := out.Chmod(0o644); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(out.Name(), to)
}
