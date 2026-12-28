package kernel

// nativeAdd is the native code of TestNative.
func nativeAdd() (code []byte) {
	code = append(code,
		0x48, 0x85, 0xff, // test rdi, rdi
		0x74, 0, // jz the host (patched below)
		0x48, 0xff, 0x00, // inc qword [rax]
		0x48, 0x8d, 0x04, 0x37, // lea rax, [rdi + rsi]
	)
	code = append(code, changeAll()...)
	code = append(code, 0x31, 0xd2, 0xc3) // xor edx, edx; ret
	code[4] = byte(len(code) - 5)
	code = append(code, changeAll()...)
	return append(code,
		0xb8, 0x34, 0x12, 0, 0, // mov eax, 0x1234
		0xba, 1, 0, 0, 0, // mov edx, 1
		0xc3)
}

// changeAll writes ones to the registers that native code may change, but
// for RAX and RDX.
func changeAll() (code []byte) {
	for _, r := range []byte{1, 6, 7} { // rcx, rsi, rdi
		code = append(code, 0x48, 0xc7, 0xc0|r, 0xff, 0xff, 0xff, 0xff)
	}
	for _, r := range []byte{2, 3} { // r10, r11
		code = append(code, 0x49, 0xc7, 0xc0|r, 0xff, 0xff, 0xff, 0xff)
	}
	for r := range byte(8) {
		code = append(code, 0x66, 0x0f, 0x76, 0xc0|r<<3|r) // pcmpeqd xmm, xmm
	}
	return code
}
