package roomette

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adrianliechti/roomette/internal/hostfile"
	"github.com/adrianliechti/roomette/internal/virtio"
)

// A guest's disks are virtio-blk devices (virtio 1.2, 5.2), which the
// kernel's stock driver serves as /dev/vda, /dev/vdb and so on. A request is
// a header, the data, and a byte for how it ended.
const (
	blkIn          = 0  // read
	blkOut         = 1  // write
	blkFlush       = 4  // have what was written reach the disk
	blkGetID       = 8  // the disk's serial number
	blkDiscard     = 11 // forget ranges
	blkWriteZeroes = 13 // have ranges read as zeros

	blkOK          = 0
	blkIOError     = 1
	blkUnsupported = 2

	blkSegMax          = 1 << 2  // config.seg_max is valid
	blkReadOnly        = 1 << 5  // the disk is not to be written
	blkFlushes         = 1 << 9  // writes are cached until a flush
	blkMultiQueue      = 1 << 12 // config.num_queues is valid
	blkDiscards        = 1 << 13
	blkWritesZeroes    = 1 << 14
	blkQueueSize       = 128
	blkSegments        = 254 // a request's data buffers at most
	blkSectorsAtOnce   = 1 << 22
	blkDiscardAlign    = 8 // sectors: a page
	blkRangeSize       = 16
	blkHeaderSize      = 16
	blkConfigSize      = 60
	blkIDSize          = 20
	blkRangesAtOnce    = 1
	blkMaxQueues       = MaxCPUs
	blkConfigQueues    = 34
	blkConfigDiscard   = 36
	blkConfigWriteZero = 48
)

// A disk is a Disk as the guest has it while it runs. Its worker and the
// guest's CPUs that send requests serve them at the same time, as a disk
// with a queue of many may: the kernel sends no request that depends on one
// that has not ended, and a flush is for the writes that ended before it.
type disk struct {
	Disk
	id       string
	nqueues  int
	flushing sync.Mutex  // wait for a flush on another queue before testing unsynced
	unsynced atomic.Bool // written since the last flush began
	noPunch  atomic.Bool // the host's file system frees no part of File
	timing   sync.Mutex
	stats    *[4]hostTime // with ROOMETTE_DEBUG=stats: reads, writes, flushes, discards and write-zeroes

	queues []*virtio.Queue
	wake   func()
	chains sync.Pool
	// The worker serves the requests that the CPUs hand it while they go
	// on. spin has it look for the next one for a while before it sleeps,
	// and inflight counts what it has and did not finish, for a CPU that
	// is about to idle (awaitDisks).
	work     chan *blkRequest
	worker   sync.WaitGroup
	spin     bool
	inflight atomic.Int32
	// done is what the worker finished, for a CPU to return (Serve).
	mu sync.Mutex
	// +checklocks:mu
	done []*blkRequest
}

// prepareDisks is the disks of a guest with cpus CPUs.
func prepareDisks(configured []Disk, cpus int) ([]*disk, error) {
	disks := make([]*disk, len(configured))
	for i, d := range configured {
		if o := d.Overlay; o != nil {
			if d.File != nil || d.Image != nil {
				return nil, fmt.Errorf("disk %d: an overlay and a file or image", i)
			}
			if d.Size == 0 {
				d.Size = o.Size()
			}
			if d.Size > o.Size() {
				return nil, fmt.Errorf("disk %d: capacity %d beyond its overlay's %d", i, d.Size, o.Size())
			}
		}
		if d.Size < 0 || d.Size > math.MaxInt64-511 {
			return nil, fmt.Errorf("disk %d: invalid capacity %d", i, d.Size)
		}
		d.Size = (d.Size + 511) &^ 511
		disks[i] = &disk{Disk: d, id: fmt.Sprintf("roomette-%d", i), nqueues: min(max(cpus, 1), blkMaxQueues)}
		disks[i].chains.New = func() any { return new(virtio.Chain) }
	}
	return disks, nil
}

// A blkRequest is one of the driver's while the host serves it.
type blkRequest struct {
	queue  *virtio.Queue
	head   uint16
	op     uint32
	off    int64
	length int64
	bufs   [][]byte // the data, in the guest's memory
	status []byte   // where the driver reads how it ended
}

func (d *disk) ID() uint32 { return virtio.IDBlock }

func (d *disk) Features() uint64 {
	f := uint64(blkSegMax | blkMultiQueue)
	if d.readOnly() {
		return f | blkReadOnly
	}
	f |= blkFlushes | blkWritesZeroes
	if hostfile.CanPunch {
		f |= blkDiscards
	}
	return f
}

// Config is struct virtio_blk_config.
func (d *disk) Config() []byte {
	c := make([]byte, blkConfigSize)
	binary.LittleEndian.PutUint64(c[0:], uint64(d.Size)/512)
	binary.LittleEndian.PutUint32(c[12:], blkSegments)
	binary.LittleEndian.PutUint16(c[blkConfigQueues:], uint16(d.nqueues))
	// One range a request, of any length, in whole pages: what the host
	// frees of a file.
	binary.LittleEndian.PutUint32(c[blkConfigDiscard:], blkSectorsAtOnce)
	binary.LittleEndian.PutUint32(c[blkConfigDiscard+4:], blkRangesAtOnce)
	binary.LittleEndian.PutUint32(c[blkConfigDiscard+8:], blkDiscardAlign)
	binary.LittleEndian.PutUint32(c[blkConfigWriteZero:], blkSectorsAtOnce)
	binary.LittleEndian.PutUint32(c[blkConfigWriteZero+4:], blkRangesAtOnce)
	c[blkConfigWriteZero+8] = 1 // zeros may be written by freeing the range
	return c
}

func (d *disk) Queues() []uint16 { return slices.Repeat([]uint16{blkQueueSize}, d.nqueues) }

// Start gives the disk a worker. One worker a disk reads ahead faster than
// two, which can serve a file's requests out of their order.
func (d *disk) Start(_ uint64, queues []*virtio.Queue, wake func()) {
	d.queues, d.wake = queues, wake
	// The driver has at most a queue's size of requests in flight on each
	// queue, and so handing one over never waits.
	work := make(chan *blkRequest, len(queues)*blkQueueSize)
	d.work = work
	d.worker.Add(1)
	go func() {
		defer d.worker.Done()
		for {
			r, ok := next(work, d.spin)
			if !ok {
				return
			}
			r.status[0] = d.serve(r)
			d.mu.Lock()
			d.done = append(d.done, r)
			d.mu.Unlock()
			d.inflight.Add(-1)
			wake()
		}
	}()
}

// Stop ends the worker once it has served what it was given. An overlay
// is flushed then, so that what the guest wrote is found again.
func (d *disk) Stop() {
	if d.work != nil {
		close(d.work)
		d.worker.Wait()
		d.work = nil
	}
	if d.Overlay != nil && d.unsynced.Swap(false) && d.Overlay.flush(d.Sync) != nil {
		d.unsynced.Store(true)
	}
	d.mu.Lock()
	d.done = nil
	d.mu.Unlock()
	d.queues = nil
}

// spin is how long a disk's worker looks for its next request, and the
// kernel's first CPU, where it would idle, for one that it waits on to
// finish, before they sleep: waking a thread takes longer than reading from
// the host's cache, and a guest that reads or writes a block at a time
// waits on each. They spin only where the host has processors to spare
// besides the guest's CPUs.
const spin = 50 * time.Microsecond

// next is the worker's next request, or false once there are none.
func next(work chan *blkRequest, spinning bool) (*blkRequest, bool) {
	for start := time.Now(); spinning && time.Since(start) < spin; {
		select {
		case r, ok := <-work:
			return r, ok
		default:
		}
	}
	r, ok := <-work
	return r, ok
}

// inlineMax is the most that a read or a write served where it is sent
// moves (Kick).
const inlineMax = 64 << 10

// Kick takes the requests of a queue, on whichever of the guest's CPUs sent
// them. It ends at once a request that is wrong, with its status. It serves
// there a read or a write of at most inlineMax, or a flush: the CPU usually
// waits on such a request, and it costs less served there than the wakeups
// of a worker and of the kernel would add. Else it hands the request to the
// disk's worker, and the kernel goes on: read-ahead and write-back, which
// move more at once and several requests at a time, then overlap with the
// guest's work.
func (d *disk) Kick(i int) {
	if i >= len(d.queues) {
		return
	}
	q := d.queues[i]
	c := d.chains.Get().(*virtio.Chain)
	defer d.chains.Put(c)
	for q.Pop(c) {
		var r blkRequest
		status, ok := d.request(c, &r)
		if !ok {
			// Not a request: no room for how it ended.
			q.Push(c.Head, 0)
			q.Interrupt()
			continue
		}
		r.queue, r.head = q, c.Head
		here := r.op == blkGetID || r.op <= blkFlush && r.length <= inlineMax
		if status == blkOK && d.work != nil && !here {
			// The chain's slices are the next request's from here on.
			handed := r
			handed.bufs = append([][]byte(nil), r.bufs...)
			d.inflight.Add(1)
			d.work <- &handed
			continue
		}
		if status == blkOK {
			status = d.serve(&r)
		}
		r.status[0] = status
		q.Push(r.head, r.written())
		q.Interrupt()
	}
}

// Serve returns what the worker finished.
func (d *disk) Serve() {
	d.mu.Lock()
	done := d.done
	d.done = nil
	d.mu.Unlock()
	for _, r := range done {
		r.queue.Push(r.head, r.written())
		r.queue.Interrupt()
	}
}

// written is how much of a request's buffers the host wrote: a read's
// data, and the status.
func (r *blkRequest) written() uint32 {
	if r.op == blkIn || r.op == blkGetID {
		return uint32(r.length) + 1
	}
	return 1
}

// request reads the driver's request from a chain: what it asks for, and
// with a status other than blkOK how it ends at once. It says false for a
// chain that is not a request.
func (d *disk) request(c *virtio.Chain, r *blkRequest) (uint8, bool) {
	var header [blkHeaderSize]byte
	in := c.In
	if len(in) == 0 || virtio.Size(c.Out) < blkHeaderSize {
		return 0, false
	}
	virtio.Read(header[:], c.Out)
	out := virtio.Skip(c.Out, blkHeaderSize)
	// The status is the last byte that the driver gave the device.
	last := in[len(in)-1]
	r.status = last[len(last)-1:]
	if in = in[:len(in)-1]; len(last) > 1 {
		in = append(in, last[:len(last)-1])
	}
	r.op = binary.LittleEndian.Uint32(header[:])
	sector := binary.LittleEndian.Uint64(header[8:])
	switch r.op {
	case blkIn:
		r.bufs = in
	case blkOut:
		if d.readOnly() {
			return blkIOError, true
		}
		r.bufs = out
	case blkFlush:
		return blkOK, true
	case blkGetID:
		r.bufs = in
		r.length = int64(min(virtio.Size(in), blkIDSize))
		return blkOK, true
	case blkDiscard, blkWriteZeroes:
		// One range: its first sector, how many, and whether zeros may be
		// written by freeing them.
		var ranges [blkRangeSize]byte
		if d.readOnly() || virtio.Size(out) != blkRangeSize {
			return blkIOError, true
		}
		virtio.Read(ranges[:], out)
		sector = binary.LittleEndian.Uint64(ranges[:])
		count := uint64(binary.LittleEndian.Uint32(ranges[8:]))
		if sector > uint64(d.Size)/512 || count > uint64(d.Size)/512-sector {
			return blkIOError, true
		}
		r.off, r.length = int64(sector)*512, int64(count)*512
		return blkOK, true
	default:
		return blkUnsupported, true
	}
	length := uint64(virtio.Size(r.bufs))
	if length%512 != 0 || sector > uint64(d.Size)/512 || length > uint64(d.Size)-sector*512 {
		return blkIOError, true
	}
	r.off, r.length = int64(sector)*512, int64(length)
	return blkOK, true
}

// serve does what a request asks of its disk, and says how it ended.
func (d *disk) serve(r *blkRequest) uint8 {
	if d.stats != nil {
		defer func(start time.Time) {
			kind := 3
			switch r.op {
			case blkIn:
				kind = 0
			case blkOut:
				kind = 1
			case blkFlush:
				kind = 2
			}
			d.timing.Lock()
			t := &d.stats[kind]
			t.calls, t.bytes, t.d = t.calls+1, t.bytes+uint64(r.length), t.d+time.Since(start)
			d.timing.Unlock()
		}(time.Now())
	}
	switch r.op {
	case blkIn:
		switch {
		case d.Image != nil:
			return blkStatus(hostfile.ReadAll(d.Image, r.bufs, r.off))
		case d.Overlay != nil:
			return blkStatus(d.Overlay.readv(r.bufs, r.off))
		}
		return blkStatus(hostfile.Readv(d.File, r.bufs, r.off))
	case blkOut:
		var err error
		if d.Overlay != nil {
			err = d.Overlay.writev(r.bufs, r.off)
		} else {
			err = hostfile.Writev(d.File, r.bufs, r.off)
		}
		d.unsynced.Store(true)
		return blkStatus(err)
	case blkFlush:
		d.flushing.Lock()
		defer d.flushing.Unlock()
		// Writes that end from here on are the next flush's. A flush with
		// nothing written since the last one has nothing to do.
		if !d.readOnly() && d.unsynced.Swap(false) && d.sync() != nil {
			d.unsynced.Store(true)
			return blkIOError
		}
	case blkGetID:
		var id [blkIDSize]byte
		copy(id[:], d.id)
		virtio.Write(r.bufs, id[:])
	case blkDiscard:
		// What a discarded range reads as is the kernel's to forget: a
		// file system that cannot free it keeps it as it was.
		if d.Overlay != nil {
			err := d.Overlay.zero(r.off, r.length, true)
			d.unsynced.Store(true)
			return blkStatus(err)
		}
		if d.punch(r.off, r.length) == nil {
			d.unsynced.Store(true)
		}
	case blkWriteZeroes:
		// Mark the disk after the work, as for a write. A concurrent
		// flush can run before the overlay has even marked its map.
		defer d.unsynced.Store(true)
		if d.Overlay != nil {
			return blkStatus(d.Overlay.zero(r.off, r.length, false))
		}
		if d.punch(r.off, r.length) != nil && hostfile.WriteZeros(d.File, r.off, r.length) != nil {
			return blkIOError
		}
	}
	return blkOK
}

// sync is what a flush does.
func (d *disk) sync() error {
	if d.Overlay != nil {
		return d.Overlay.flush(d.Sync)
	}
	return syncFile(d.File, d.Sync)
}

func blkStatus(err error) uint8 {
	if err != nil {
		return blkIOError
	}
	return blkOK
}
