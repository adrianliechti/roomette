//go:build !linux

package roomette

import "testing"

func hostXattrs(*testing.T, string) {}

func hostShareFiles(*testing.T, string, string) {}
