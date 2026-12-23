// Newcode is a guest program for TestGuestSwitch, which builds it. It runs
// code that it has just written, and has another process run it from memory
// that they share, between system calls and stretches without any.
package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"unsafe"
)

const rounds = 3000

func call(code unsafe.Pointer) uint64
func clean(code unsafe.Pointer, size uintptr)

func shared() []byte {
	f, err := os.OpenFile("/tmp/code", os.O_RDWR|os.O_CREATE, 0o700)
	check(err)
	check(f.Truncate(4096))
	b, err := syscall.Mmap(int(f.Fd()), 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE|syscall.PROT_EXEC, syscall.MAP_SHARED)
	check(err)
	return b
}

func check(err error) {
	if err != nil {
		fmt.Println("FAIL", err)
		os.Exit(1)
	}
}

// write makes a function that returns value.
func write(b []byte, value uint32) {
	if runtime.GOARCH == "arm64" {
		binary.LittleEndian.PutUint32(b, 0x52800000|value<<5) // MOVZ W0
		binary.LittleEndian.PutUint32(b[4:], 0xd65f03c0)      // RET
	} else {
		b[0] = 0xb8 // MOV EAX
		binary.LittleEndian.PutUint32(b[1:], value)
		b[5] = 0xc3
	}
	clean(unsafe.Pointer(&b[0]), 64)
}

func main() {
	code := shared()
	at := unsafe.Pointer(&code[0])
	in := bufio.NewReader(os.Stdin)
	if len(os.Args) > 1 {
		for {
			if _, err := in.ReadByte(); err != nil {
				return
			}
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], call(at))
			os.Stdout.Write(b[:])
		}
	}
	child := exec.Command("/proc/self/exe", "child")
	to, err := child.StdinPipe()
	check(err)
	from, err := child.StdoutPipe()
	check(err)
	check(child.Start())
	sum := uint64(1)
	for i := uint32(0); i < rounds; i++ {
		write(code, i)
		if got := call(at); got != uint64(i) {
			fmt.Printf("FAIL round %d ran %d\n", i, got)
			return
		}
		to.Write([]byte{0})
		var b [8]byte
		_, err := from.Read(b[:])
		check(err)
		if got := binary.LittleEndian.Uint64(b[:]); got != uint64(i) {
			fmt.Printf("FAIL round %d ran %d in the other process\n", i, got)
			return
		}
		if i%500 == 499 {
			for range 20_000_000 { // long enough to run directly
				sum = sum*6364136223846793005 + 1
			}
		}
	}
	to.Close()
	check(child.Wait())
	if sum == 0 {
		return
	}
	fmt.Println("newcode ok")
}
