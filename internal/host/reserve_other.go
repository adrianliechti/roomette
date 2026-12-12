//go:build (arm64 || amd64) && !darwin && !linux && !windows

package host

import "errors"

func Reserve(uint64) ([]byte, error) {
	return nil, errors.New("host: no address space to reserve on this system")
}
func Commit([]byte) error     { return nil }
func CommitRead([]byte) error { return errors.New("host: no read-only commits on this system") }
func Release([]byte)          {}
