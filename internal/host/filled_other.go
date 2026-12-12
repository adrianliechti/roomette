//go:build !linux && (arm64 || amd64)

package host

import "errors"

// MapFilled is for Linux, where memory files are: elsewhere the caller
// fills the words in itself.
func MapFilled(uintptr, int, uint64) error {
	return errors.New("host: no filled mappings on this system")
}
