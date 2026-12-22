//go:build amd64 || arm64

package host

func fence()

// pause waits for a fraction of a microsecond, as the processor would have
// a loop wait that looks for what another processor writes.
func pause()
