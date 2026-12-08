//go:build !linux && !darwin

package roomette

import "os"

func allocated(*os.File) (int64, bool) { return 0, false }
