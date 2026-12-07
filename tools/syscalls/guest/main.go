// Command guest is run.py's guest: it boots a guest whose init is a
// script, with two shares, "tests", a directory that the guest reads, and
// "out", one that it writes, and copies the console to standard output. It
// ends when the guest powers off, or with status 3 when the guest has
// printed nothing for -quiet: a test that hung so that the guest's own
// timeout did not end it.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"sync/atomic"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/virtiofs"
)

// A watched is the console, which says when the guest last printed.
type watched struct {
	w    io.Writer
	last atomic.Int64
}

func (c *watched) Write(p []byte) (int, error) {
	c.last.Store(time.Now().UnixNano())
	return c.w.Write(p)
}

func main() {
	tests := flag.String("tests", "", "the directory that the guest reads")
	out := flag.String("out", "", "the directory that the guest writes")
	script := flag.String("script", "", "the guest's init")
	cpus := flag.Int("cpus", 2, "how many CPUs the guest has")
	kernel := flag.String("kernel", "", "a kernel bundle to boot instead of the embedded one")
	quiet := flag.Duration("quiet", 10*time.Minute, "how long the guest may print nothing")
	flag.Parse()

	init, err := os.ReadFile(*script)
	if err != nil {
		log.Fatal(err)
	}
	read, err := virtiofs.NewDir(*tests)
	if err != nil {
		log.Fatal(err)
	}
	write, err := virtiofs.NewDir(*out)
	if err != nil {
		log.Fatal(err)
	}
	k := roomette.Bundle
	if *kernel != "" {
		if k, err = roomette.KernelBytes(*kernel); err != nil {
			log.Fatal(err)
		}
	}

	console := &watched{w: os.Stdout}
	console.last.Store(time.Now().UnixNano())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var hung atomic.Bool
	go func() {
		for range time.Tick(time.Second) {
			if time.Since(time.Unix(0, console.last.Load())) > *quiet {
				hung.Store(true)
				cancel()
				return
			}
		}
	}()
	err = roomette.Run(ctx, roomette.Config{
		Kernel:    k,
		CPUs:      *cpus,
		Console:   console,
		InitFiles: map[string][]byte{"init": init},
		Shares: []roomette.Share{
			{Tag: "tests", FS: virtiofs.ReadOnlyFS(read)},
			{Tag: "out", FS: write},
		},
	})
	switch {
	case hung.Load():
		fmt.Printf("\nthe guest printed nothing for %v\n", *quiet)
		os.Exit(3)
	case err != nil:
		fmt.Printf("\n%v\n", err)
		os.Exit(2)
	}
}
