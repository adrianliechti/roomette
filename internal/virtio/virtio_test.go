package virtio

import "testing"

// idle is a device that does nothing but keep the wake it was started with.
type idle struct{ wake func() }

func (d *idle) ID() uint32                           { return IDBalloon }
func (d *idle) Features() uint64                     { return 0 }
func (d *idle) Config() []byte                       { return nil }
func (d *idle) Queues() []uint16                     { return nil }
func (d *idle) Start(_ uint64, _ []*Queue, w func()) { d.wake = w }
func (d *idle) Kick(int)                             {}
func (d *idle) Serve()                               {}
func (d *idle) Stop()                                {}

// A device's goroutine may call wake after the guest ended and its memory
// is gone: the bus has no CPU woken then.
func TestWakeAfterClose(t *testing.T) {
	d := &idle{}
	kicks := 0
	b := NewBus(make([]byte, 4096), []Device{d}, func(int) { kicks++ })
	b.Status(0, statusDriverOK)
	if d.wake == nil {
		t.Fatal("the device was not started")
	}
	d.wake()
	if kicks != 1 || !b.Waiting() {
		t.Fatalf("%d kicks, waiting %v", kicks, b.Waiting())
	}
	b.Close()
	d.wake()
	if kicks != 1 {
		t.Fatalf("a wake after Close kicked a CPU: %d kicks", kicks)
	}
}
