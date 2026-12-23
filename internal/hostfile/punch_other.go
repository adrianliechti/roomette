//go:build !linux && !darwin && !windows

package hostfile

import "os"

const CanPunch = false

func Punch(*os.File, int64, int64) error { return ErrNoPunch }
