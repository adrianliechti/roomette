package hostcpu

// TranslatedZeroBlock says whether DC ZVA clears as much here as in
// translated programs, 64 bytes, and is allowed. A program asks once and
// may change between the translator and the CPU after that.
func TranslatedZeroBlock() bool { return zeroBlock() == 4 } // 4<<4 bytes

func zeroBlock() uint64
