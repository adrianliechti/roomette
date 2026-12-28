package capybara

import (
	"context"
	"errors"
	"runtime"
	"syscall"
	"testing"

	"github.com/adrianliechti/roomette/accel"
)

func TestDecodeExit(t *testing.T) {
	const address = 0x12345678
	for event, want := range []accel.Exit{
		{Reason: accel.TimeSliceExpired},
		{Reason: accel.Syscall},
		{Reason: accel.PageFault, Address: address, Access: accel.Read},
		{Reason: accel.PageFault, Address: address, Access: accel.Write},
		{Reason: accel.PageFault, Address: address, Access: accel.Execute},
		{Reason: accel.InterpretOne},
	} {
		if got, err := decodeExit(uintptr(event), address, 0); err != nil || got != want {
			t.Errorf("event %d returned %+v, %v, want %+v", event, got, err, want)
		}
	}
	if exit, err := decodeExit(0, 0, syscall.ENOSYS); err != nil || exit.Reason != accel.InterpretSlice {
		t.Fatalf("unsupported frame returned %+v, %v", exit, err)
	}
	if _, err := decodeExit(0, 0, syscall.EFAULT); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("bad frame returned %v", err)
	}
	if _, err := decodeExit(6, 0, 0); err == nil {
		t.Error("accepted an unknown event")
	}
}

func TestOpen(t *testing.T) {
	cfg := accel.Config{Arch: runtime.GOARCH, CPUs: 1, ABIVersion: accel.ABIVersion}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Open(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled Open returned %v", err)
	}
	for _, invalid := range []accel.Config{
		{Arch: "other", CPUs: 1, ABIVersion: accel.ABIVersion},
		{Arch: cfg.Arch, CPUs: 2, ABIVersion: accel.ABIVersion},
		{Arch: cfg.Arch, CPUs: 1, ABIVersion: accel.ABIVersion + 1},
	} {
		if _, err := Open(t.Context(), invalid); !errors.Is(err, accel.ErrUnavailable) {
			t.Errorf("Open(%+v) returned %v", invalid, err)
		}
	}
	if runtime.GOOS != "linux" {
		if _, err := Open(t.Context(), cfg); !errors.Is(err, accel.ErrUnavailable) {
			t.Errorf("Open on %s returned %v", runtime.GOOS, err)
		}
	}
}

func TestVCPU(t *testing.T) {
	v := &vm{features: 1}
	if _, err := v.NewVCPU(1); err == nil {
		t.Fatal("created a second vCPU")
	}
	c := &vcpu{vm: v}
	space := accel.AddressSpace{PhysicalBase: 1 << 12, PageTableRoot: 2 << 12}
	for i := range uint64(maxFlushes) {
		if err := c.Flush(accel.Invalidation{Space: space, Start: i << 12, End: (i + 1) << 12}); err != nil {
			t.Fatal(err)
		}
	}
	if want := (flush{1 << 12, 2 << 12, 15 << 12, 16 << 12}); c.link.Pending != maxFlushes || c.flushes[15] != want {
		t.Fatalf("%d flushes are pending, last %+v, want %+v", c.link.Pending, c.flushes[15], want)
	}
	// One more than fit drops every address space, as does a flush of all.
	for _, change := range []accel.Invalidation{{Space: space, End: ^uint64(0)}, {Space: space, End: 1 << 12}, {AllSpaces: true}} {
		if err := c.Flush(change); err != nil || c.link.Pending != flushAll {
			t.Fatalf("flush %+v left %d pending, %v", change, c.link.Pending, err)
		}
	}
	if exit, err := c.Run(accel.Entry{Features: 0}); err != nil || exit.Reason != accel.InterpretSlice {
		t.Fatalf("reduced feature set returned %+v, %v", exit, err)
	}
}
