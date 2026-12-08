//go:build !amd64 && !arm64

package x64

// Code is the host code of translators, which this host has none of.
type Code struct{}

// NewCode makes code for the translators of a guest's CPUs.
func NewCode(several bool) *Code { return &Code{} }

// ShareCode makes the CPU's translator run code that the translators of
// the guest's other CPUs run too.
func (c *CPU) ShareCode(code *Code) {}

// Full reports whether the code is to start again.
func (c *Code) Full() bool { return false }

// Reset starts the code again.
func (c *Code) Reset() {}

func (c *Code) opened([]byte) {}
