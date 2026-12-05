package roomette

import (
	"time"

	"github.com/adrianliechti/roomette/internal/virtio"
	"github.com/adrianliechti/roomette/virtiofs"
)

// A Share is a file system of the host that the guest mounts, by its tag:
//
//	mount -t virtiofs TAG DIRECTORY
//
// The guest's programs and the host's have the same files, each at once
// with what the other does to them.
type Share struct {
	// Tag is the share's name for the guest, of up to 36 bytes.
	Tag string
	// FS is the files: a directory of the host (virtiofs.NewDir of an
	// os.Root), any fs.FS for a guest that only reads (virtiofs.FromFS),
	// or whatever else is a virtiofs.FS.
	FS virtiofs.FS
	// Timeout is for how long the guest's kernel goes without asking the
	// host again about a file that it asked about. With 0 it asks each
	// time and keeps nothing of a file that no program has open: the
	// guest sees what the host's programs change as they change it. With
	// a second, say, the guest keeps what it read, work on many files is
	// several times faster, and a change by the host shows that much
	// later (virtiofs.Options).
	Timeout time.Duration
}

func (s Share) device() (virtio.Device, error) {
	d, err := virtiofs.New(s.Tag, s.FS, virtiofs.Options{Timeout: s.Timeout})
	if err != nil {
		return nil, err
	}
	return d.Virtio(), nil
}
