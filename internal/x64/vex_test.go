package x64

import (
	"encoding/hex"
	"strings"
	"testing"

	x "golang.org/x/arch/x86/x86asm"
)

// A few encodings of each kind, as GNU objdump, LLVM and an AMD EPYC take
// them (TestVEXOracle compares half a million), and forms that are no
// instruction.
func TestVEXDecode(t *testing.T) {
	for _, tc := range []struct{ hex, want string }{
		{"c5fc58c1", "vaddps ymm0, ymm0, ymm1"},
		{"c5f858c1", "vaddps xmm0, xmm0, xmm1"},
		{"c44105efc6", "vpxor ymm8, ymm15, ymm14"},
		{"c5fd6f02", "vmovdqa ymm0, ymmword ptr [rdx]"},
		{"c4e27d5a02", "vbroadcasti128 ymm0, xmmword ptr [rdx]"},
		{"c4e37d1902aa", "vextractf128 xmmword ptr [rdx], ymm0, 0xaa"},
		{"c4e1f97ec0", "vmovq rax, xmm0"},
		{"c5f97ec0", "vmovd eax, xmm0"},
		{"c4e2fd9014e0", "vpgatherdq ymm2, qword ptr [rax+8*xmm4], ymm0"},
		{"c4e3694ac340", "vblendvps xmm0, xmm2, xmm3, xmm4"},
		{"c5fa10c1", "vmovss xmm0, xmm0, xmm1"},
		{"c5fa1002", "vmovss xmm0, dword ptr [rdx]"},
		{"c5f971d010", "vpsrlw xmm0, xmm0, 0x10"},
		{"c4e3fd0001aa", "vpermq ymm0, ymmword ptr [rcx], 0xaa"},
		{"c5f877", "vzeroupper"},
		{strings.Repeat("64", 12) + "c5f877", "vzeroupper"}, // exactly 15 bytes
		{"c5fc77", "vzeroall"},
		{"4864c5fc77", "vzeroall"}, // a REX prefix that another prefix follows counts for nothing
		{"c4e2790e02", "vtestps xmm0, xmmword ptr [rdx]"},
		{"c4e37d1d0100", "vcvtps2ph xmmword ptr [rcx], ymm0, 0x0"},
		{"c4e2f9a8c1", "vfmadd213pd xmm0, xmm0, xmm1"},
		{"c4e3794b0705", "vblendvpd xmm0, xmm0, xmmword ptr [rdi], xmm0"},
	} {
		b, _ := hex.DecodeString(tc.hex)
		i, err := Decode(b)
		if err != nil || i.Len != len(b) || !IsVEX(&i) {
			t.Errorf("%s: %v %v, length %d", tc.hex, i, err, i.Len)
			continue
		}
		if got := strings.Replace(x.IntelSyntax(i, 0, nil), "ptr fs:", "ptr ", 1); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.hex, got, tc.want)
		}
	}
	for _, tc := range []struct{ hex, why string }{
		{"c5f57ec0", "VMOVD of 256 bits"},
		{"c4e3790001aa", "VPERMQ with VEX.W 0 (an EPYC takes it)"},
		{"c4e3fc0001aa", "VPERMQ of 128 bits"},
		{"c5f06f02", "VEX.vvvv in an instruction of two operands"},
		{"c5e877", "VZEROUPPER with VEX.vvvv"},
		{"c5f977", "VZEROUPPER with an implied prefix"},
		{strings.Repeat("64", 12) + "c5f858c1", "longer than 15 bytes"},
		{"c5f9ae10", "VLDMXCSR with an implied prefix"},
		{"c4e27d9002", "a gather without SIB"},
		{"c4e27d901400", "a gather whose mask is its destination"},
		{"c4e27d9004c0", "a gather whose index is its destination"},
		{"c5f9711010", "a shift by a constant of memory"},
		{"66c5f858c1", "an operand size prefix"},
		{"f3c5f858c1", "a repeat prefix"},
		{"f0c5f858c1", "a lock prefix"},
		{"48c5f858c1", "REX"},
		{"c4e07858c1", "map 0"},
		{"c4e47858c1", "map 4"},
		{"c4e279dcc1", "VAESENC, which x86-64-v3 does not have"},
		{"c4e2795000", "VPDPBUSD, which x86-64-v3 does not have"},
		{"c5f841c1", "KANDW of 128 bits"},
		{"c578904101", "KMOVW from memory with VEX.R"},
	} {
		b, _ := hex.DecodeString(tc.hex)
		if i, err := Decode(b); err == nil && i.Op != 0 {
			t.Errorf("%s (%s) decodes to %v", tc.hex, tc.why, i)
		}
	}
}

func TestVEXRegisterAddressSize(t *testing.T) {
	// VMASKMOVDQU has register operands and an implicit address in EDI.
	b := []byte{0x67, 0xc5, 0xf9, 0xf7, 0xc1}
	i, err := Decode(b)
	if err != nil || i.Op != x.VMASKMOVDQU || i.Len != len(b) || i.AddrSize != 32 {
		t.Fatalf("VMASKMOVDQU: %v, address size %d, error %v", i, i.AddrSize, err)
	}
}
