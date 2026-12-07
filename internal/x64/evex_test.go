package x64

import (
	"encoding/hex"
	"strings"
	"testing"

	x "golang.org/x/arch/x86/x86asm"
)

// A few encodings of each kind of AVX-512 as GNU objdump has them, with a
// displacement of 8 bits that is a multiple of what the memory operand
// says (TestEVEXOracle compares a quarter of a million with disassemblers
// and a processor), and forms that the processor refuses or that are of
// later extensions.
func TestEVEXDecode(t *testing.T) {
	for _, tc := range []struct{ hex, gnu string }{
		// A full vector: 64 bytes; a broadcast: its element.
		{"62f16cc9584801", "vaddps zmm1{k1}{z},zmm2,ZMMWORD PTR [rax+0x40]"},
		{"62f16c58584801", "vaddps zmm1,zmm2,DWORD BCST [rax+0x4]"},
		{"62f1ed385848ff", "vaddpd ymm1,ymm2,QWORD BCST [rax-0x8]"},
		{"62f1ff28124801", "vmovddup ymm1,YMMWORD PTR [rax+0x20]"},
		{"62f1ff08124801", "vmovddup xmm1,QWORD PTR [rax+0x8]"},
		// A scalar: its element.
		{"62f16e0a584804", "vaddss xmm1{k2},xmm2,DWORD PTR [rax+0x10]"},
		{"62f3ed0827480102", "vgetmantsd xmm1,xmm2,QWORD PTR [rax+0x8],0x2"},
		{"62e1fd086e4801", "vmovq xmm17,QWORD PTR [rax+0x8]"},
		{"62e17d087e4801", "vmovd DWORD PTR [rax+0x4],xmm17"},
		{"62e36d0020480103", "vpinsrb xmm17,xmm18,BYTE PTR [rax+0x1],0x3"},
		// Half, a quarter or an eighth of the vector.
		{"62f27d48314801", "vpmovzxbd zmm1,XMMWORD PTR [rax+0x10]"},
		{"62f27d48244801", "vpmovsxwq zmm1,XMMWORD PTR [rax+0x10]"},
		{"62f27e49314801", "vpmovdb XMMWORD PTR [rax+0x10]{k1},zmm1"},
		{"62f27e49354801", "vpmovqd YMMWORD PTR [rax+0x20]{k1},zmm1"},
		{"62f17c495a4801", "vcvtps2pd zmm1{k1},YMMWORD PTR [rax+0x20]"},
		{"62f37d491d480104", "vcvtps2ph YMMWORD PTR [rax+0x20]{k1},zmm1,0x4"},
		// Tuples: of one element, of four and of eight.
		{"62f27d48184801", "vbroadcastss zmm1,DWORD PTR [rax+0x4]"},
		{"62f27d481a4801", "vbroadcastf32x4 zmm1,XMMWORD PTR [rax+0x10]"},
		{"62f37d4819480101", "vextractf32x4 XMMWORD PTR [rax+0x10],zmm1,0x1"},
		{"62f36d483a480101", "vinserti32x8 zmm1,zmm2,YMMWORD PTR [rax+0x20],0x1"},
		// Compress and expand: an element.
		{"62f27d498a4802", "vcompressps ZMMWORD PTR [rax+0x8]{k1},zmm1"},
		{"62f2fdc9884802", "vexpandpd zmm1{k1}{z},ZMMWORD PTR [rax+0x10]"},
		// Gathers and scatters: an element, and V' extends the index.
		{"62f27d49904c9001", "vpgatherdd zmm1{k1},DWORD PTR [rax+zmm2*4+0x4]"},
		{"62f2fd49a04cd001", "vpscatterdq QWORD PTR [rax+ymm2*8+0x8]{k1},zmm1"},
		{"62f27d49a34c9001", "vscatterqps DWORD PTR [rax+zmm2*4+0x4]{k1},ymm1"},
		{"62f2fd41934cd001", "vgatherqpd zmm1{k1},QWORD PTR [rax+zmm18*8+0x8]"},
		// Registers 16 to 31, and with REX's extensions.
		{"62816d40fecf", "vpaddd zmm17,zmm18,zmm31"},
		{"6201ad03d44c67fe", "vpaddq xmm25{k3},xmm26,XMMWORD PTR [r15+r12*2-0x20]"},
		{"62e3fd0816c801", "vpextrq rax,xmm17,0x1"},
		// Roundings and no exceptions.
		{"62f16c7858cb", "vaddps zmm1,zmm2,zmm3{rz-sae}"},
		{"62f16c185fcb", "vmaxps zmm1,zmm2,zmm3{sae}"},
		{"62f1fe18e6ca", "vcvtqq2pd zmm1,zmm2{rn-sae}"},
		{"62f3ed1850cb05", "vrangepd zmm1,zmm2,zmm3{sae},0x5"},
		{"62f1ef587bc8", "vcvtusi2sd xmm1,xmm2,rax{ru-sae}"},
		{"62f1fe1878c1", "vcvttss2usi rax,xmm1{sae}"},
		{"62f27d1813ca", "vcvtph2ps zmm1,ymm2{sae}"},
		// Into an opmask register, and from one.
		{"62f16c4ac2cb01", "vcmpltps k1{k2},zmm2,zmm3"},
		{"62f36d481ecb01", "vpcmpltud k1,zmm2,zmm3"},
		{"62f3fd48660822", "vfpclasspd k1,ZMMWORD PTR [rax],0x22"},
		{"62f37d5866082a", "vfpclassps k1,DWORD BCST [rax],0x2a"},
		{"62f26e4826cb", "vptestnmb k1,zmm2,zmm3"},
		{"62f27e4829c9", "vpmovb2m k1,zmm1"},
		{"62f27e4828c9", "vpmovm2b zmm1,k1"},
		{"62f2fe482aca", "vpbroadcastmb2q zmm1,k2"},
		// The other new instructions.
		{"62f36d4825cbca", "vpternlogd zmm1,zmm2,zmm3,0xca"},
		{"62f36d5954480203", "vfixupimmps zmm1{k1},zmm2,DWORD BCST [rax+0x8],0x3"},
		{"62f27d48c4ca", "vpconflictd zmm1,zmm2"},
		{"62f2fda944ca", "vplzcntq ymm1{k1}{z},ymm2"},
		{"62f36d4842cb04", "vdbpsadbw zmm1,zmm2,zmm3,0x4"},
		{"62f1f54872e203", "vpsraq zmm1,zmm2,0x3"},
		{"62f1f548726002" + "03", "vpsraq zmm1,ZMMWORD PTR [rax+0x80],0x3"},
		{"62f2ed4812cb", "vpsllvw zmm1,zmm2,zmm3"},
		{"62f2ed587e08", "vpermt2q zmm1,zmm2,QWORD BCST [rax]"},
		{"62f3ed4843cb4e", "vshufi64x2 zmm1,zmm2,zmm3,0x4e"},
		{"62f2ed4840cb", "vpmullq zmm1,zmm2,zmm3"},
		{"62f2fd484cca", "vrcp14pd zmm1,zmm2"},
		{"62f2fd481fca", "vpabsq zmm1,zmm2"},
		{"62f26d4815cb", "vprolvd zmm1,zmm2,zmm3"},
		{"62f1754872ca03", "vprold zmm1,zmm2,0x3"},
		{"62f3ed4803cb03", "valignq zmm1,zmm2,zmm3,0x3"},
		{"62f27e4812d1", "vpmovusqb xmm1,zmm2"},
		{"62f2ed4966cb", "vpblendmw zmm1{k1},zmm2,zmm3"},
		{"62f17fc96f08", "vmovdqu8 zmm1{k1}{z},ZMMWORD PTR [rax]"},
		{"62f17c49114801", "vmovups ZMMWORD PTR [rax+0x40]{k1},zmm1"},
		{"62f27d487cc8", "vpbroadcastd zmm1,eax"},
		// The VEX instructions of the opmask registers.
		{"c5f890ca", "kmovw k1,k2"},
		{"c4e1f89008", "kmovq k1,QWORD PTR [rax]"},
		{"c5fb93c1", "kmovd eax,k1"},
		{"c5ec41cb", "kandw k1,k2,k3"},
		{"c4e1ec42cb", "kandnq k1,k2,k3"},
		{"c5ed46cb", "kxnorb k1,k2,k3"},
		{"c4e1f944ca", "knotd k1,k2"},
		{"c5f898ca", "kortestw k1,k2"},
		{"c4e1f899ca", "ktestq k1,k2"},
		{"c4e3f932ca03", "kshiftlw k1,k2,0x3"},
		{"c4e3f931ca3f", "kshiftrq k1,k2,0x3f"},
		{"c5ed4bcb", "kunpckbw k1,k2,k3"},
		{"c4e1ed4acb", "kaddd k1,k2,k3"},
	} {
		b, _ := hex.DecodeString(tc.hex)
		i, err := Decode(b)
		if err != nil || i.Op == 0 || i.Len != len(b) {
			t.Errorf("%s: %v %v, length %d", tc.hex, i, err, i.Len)
			continue
		}
		got := evexText(x.IntelSyntax(i, 0, nil))
		if IsEVEX(&i) {
			got = ourEVEXText(i)
		}
		if want := evexText(tc.gnu); got != want {
			t.Errorf("%s: %s, want %s", tc.hex, got, want)
		}
	}
	for _, tc := range []struct{ hex, why string }{
		{"62f07c4858c0", "map 0"},
		{"62f47c4858c0", "map 4"},
		{"62f97c4858c0", "P0 bit 3"},
		{"62f1784858c0", "P1 bit 2 clear"},
		{"62f17c6858c0", "L'L 3 without a rounding"},
		{"62f17c4010c1", "V' with an instruction that has no EVEX.vvvv"},
		{"62f1044810c1", "EVEX.vvvv with an instruction that has none"},
		{"62f17cc91100", "EVEX.z with a store to memory"},
		{"62f37dc91d0004", "EVEX.z with VCVTPS2PH to memory"},
		{"62f17f586f00", "a broadcast in an instruction that has none"},
		{"62f17d58fec0", "EVEX.b with registers in an instruction without roundings"},
		{"62f1fd48fec0", "VPADDD with EVEX.W 1"},
		{"62f27d4890048001", "a gather without an opmask"},
		{"62f27d49900c8801", "a gather whose index is its destination"},
		{"62f27d488dc1", "VPERMB, of AVX512_VBMI"},
		{"62f27d488fc1", "VPSHUFBITQMB, of AVX512_BITALG"},
		{"62f27d4855c1", "VPOPCNTD, of AVX512_VPOPCNTDQ"},
		{"6662f16c4858c0", "an operand size prefix"},
		{"f262f16c4858c0", "a repeat prefix"},
		{"f062f16c4858c0", "a lock prefix"},
		{"4862f16c4858c0", "REX"},
		{"c5fc90ca", "KMOVW of 256 bits"},
		{"c5e890ca", "KMOVW with VEX.vvvv"},
		{"c4e1f891ca", "KMOVQ to an opmask register as ModRM.rm"},
	} {
		b, _ := hex.DecodeString(tc.hex)
		if i, err := Decode(b); err == nil && i.Op != 0 {
			t.Errorf("%s (%s) decodes to %v", tc.hex, tc.why, i)
		}
	}
}

// The displacement of 8 bits is scaled in the memory operand itself, as
// the address that the instruction computes.
func TestEVEXDisp8(t *testing.T) {
	for _, tc := range []struct {
		hex  string
		disp int64
	}{
		{"62f16cc9584801", 64},   // a full vector of 512 bits
		{"62f16c28584801", 32},   // of 256 bits
		{"62f16c58584801", 4},    // a broadcast of a doubleword
		{"62f1ed385848ff", -8},   // of a quadword
		{"62f27d48314801", 16},   // a quarter of 512 bits
		{"62f27d28314801", 8},    // of 256 bits
		{"62f27d498a4802", 8},    // VCOMPRESSPS: an element
		{"62f37d4819480101", 16}, // a tuple of four doublewords
		{"62f2fd49a04cd001", 8},  // a scatter of quadwords
	} {
		b, _ := hex.DecodeString(tc.hex)
		i, err := Decode(b)
		if err != nil {
			t.Fatalf("%s: %v", tc.hex, err)
		}
		var disp int64
		for _, a := range i.Args {
			if m, ok := a.(x.Mem); ok {
				disp = m.Disp
			}
		}
		if disp != tc.disp {
			t.Errorf("%s (%v): displacement %d, want %d", tc.hex, strings.Fields(x.IntelSyntax(i, 0, nil))[0], disp, tc.disp)
		}
	}
}

// A REX prefix counts only where the opcode follows it: two of them
// before a segment prefix leave a VEX or EVEX instruction what it is, as
// one does.
func TestRepeatedREXBeforeVEXAndEVEX(t *testing.T) {
	for _, tc := range []struct {
		hex string
		op  x.Op
	}{
		{"40402662f17c4828c1", x.VMOVAPS}, // REX REX ES vmovaps zmm0, zmm1
		{"484826c5f828c1", x.VMOVAPS},     // REX REX ES vmovaps xmm0, xmm1
		{"404836c4a17990744a02", x.KMOVB}, // REX REX SS kmovb k6, [rdx+r9*2+2]
		{"402662f17c4828c1", x.VMOVAPS},   // REX ES vmovaps zmm0, zmm1
	} {
		b, err := hex.DecodeString(tc.hex)
		if err != nil {
			t.Fatal(err)
		}
		if i, err := Decode(b); err != nil || i.Op != tc.op || i.Len != len(b) {
			t.Errorf("%s: %v %v, length %d", tc.hex, i.Op, err, i.Len)
		}
	}
}
