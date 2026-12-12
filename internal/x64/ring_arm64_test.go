package x64

// ringHas says whether the ring of calls has a call that returns to the
// guest's address pc.
func ringHas(e *engine, pc uint64) bool {
	for _, c := range e.st.ringAt() {
		if c[0] == pc {
			return true
		}
	}
	return false
}
