package kernel

import "encoding/binary"

// nativeAdd is the native code of TestNative.
func nativeAdd() (code []byte) {
	var w []uint32
	w = append(w, 0xb4000000|uint32(17*4/4)<<5) // cbz x0, the host (patched below)
	skip := len(w) - 1
	w = append(w,
		0xf9400109, // ldr x9, [x8]
		0x91000529, // add x9, x9, #1
		0xf9000109, // str x9, [x8]
		0x8b010000, // add x0, x0, x1
	)
	for r := uint32(2); r <= 17; r++ {
		w = append(w, 0x92800000|r) // movn xr, #0
	}
	for v := uint32(0); v < 32; v++ {
		w = append(w, 0x6f07e400|v) // movi vv.2d, #-1
	}
	w = append(w, 0xd2800001, 0xd65f03c0) // mov x1, #0; ret
	w[skip] = 0xb4000000 | uint32(len(w)-skip)<<5
	w = append(w, 0xd2800000|0x1234<<5, 0xd2800021, 0xd65f03c0) // mov x0, #0x1234; mov x1, #1; ret
	for _, x := range w {
		code = binary.LittleEndian.AppendUint32(code, x)
	}
	return code
}
