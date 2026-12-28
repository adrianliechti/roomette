//go:build !amd64

package x64

// Counter is for hosts with an x86-64 CPU (UseCounter).
func Counter() uint64 { panic("x64: no time-stamp counter") }
