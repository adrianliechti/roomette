package host

func dczid() uint64

// ZeroBlock is how many bytes DC ZVA sets to zero, the block of that size
// that holds its address, on this processor: 64 on those of Apple and on
// Arm's Neoverse. It is 0 where the system does not let a program use the
// instruction, which the register says too.
func ZeroBlock() int {
	id := dczid()
	if id&0x10 != 0 { // DZP: prohibited
		return 0
	}
	return 4 << (id & 0xf)
}
