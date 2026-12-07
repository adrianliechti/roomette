//go:build !linux && !darwin

package virtiofs

// A Dir has no extended attributes on this host: the guest's programs find
// none (ENOSYS, which its kernel takes for "not supported").
func (d *Dir) Xattr(string, string) ([]byte, error)       { return nil, ENOSYS }
func (d *Dir) Xattrs(string) ([]string, error)            { return nil, ENOSYS }
func (d *Dir) SetXattr(string, string, []byte, int) error { return ENOSYS }
func (d *Dir) RemoveXattr(string, string) error           { return ENOSYS }
