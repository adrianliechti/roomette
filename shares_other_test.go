//go:build !linux

package roomette

import "testing"

func hostXattrs(*testing.T, string) {}
