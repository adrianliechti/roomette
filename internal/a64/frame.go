package a64

// Offsets in struct kw_cpu and struct kw_regs (kw_emu.h).
const (
	cpuPhysBase = 0
	cpuPGD      = 8
	CPUBudget   = 24
	CPUICount   = 32

	RegSP     = 248
	RegPC     = 256
	RegNZCV   = 264
	RegFPCR   = 268
	RegFPSR   = 272
	regPSTATE = 276
	RegTPIDR  = 280
	RegV      = 288
	RegP      = 800
	RegFFR    = 832
)

// Events of kw_run (enum kw_event_kind) that the engine reports itself, and
// where struct kw_cpu keeps the last event's details.
const (
	EvBudget  = 0
	EvSyscall = 1
	evFault   = 2
	CPUEvent  = 40

	accessRead  = 0
	accessWrite = 1
)

// noPage is no page: of the exclusive monitor, and of the translators' tables.
const noPage = ^uint64(0)

// ExclKey is what the monitor holds for size bytes at va.
func ExclKey(va uint64, size uint8) uint64 {
	switch size {
	case 2:
		return va | 1<<60
	case 4:
		return va | 1<<61
	case 8:
		return va | 3<<60
	}
	return va
}
