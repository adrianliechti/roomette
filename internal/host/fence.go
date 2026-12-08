package host

// Fence is a full barrier: the accesses to memory that this thread made
// before it are seen by every other thread before those that it makes
// after, loads and stores alike. The interpreters take it where the
// guest's processor would order memory and Go's own accesses would not.
func Fence() { fence() }
