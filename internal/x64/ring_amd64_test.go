package x64

import "slices"

// ringHas says whether the ring of calls has a call that returns to the
// guest's address pc.
func ringHas(e *engine, pc uint64) bool { return slices.Contains(e.st.ring.pc[:], ^pc) }
