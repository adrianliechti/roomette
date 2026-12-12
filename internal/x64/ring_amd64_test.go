package x64

// ringHas is for a host whose translated code keeps a ring of calls: this
// one does not.
func ringHas(*engine, uint64) bool { return false }
