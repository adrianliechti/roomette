//go:build linux || darwin

package roomette

import (
	"os"
	"syscall"
)

// allocated is how much of the host's drive f takes.
func allocated(f *os.File) (int64, bool) {
	st, err := f.Stat()
	if err != nil {
		return 0, false
	}
	return st.Sys().(*syscall.Stat_t).Blocks * 512, true
}
