package x64

import (
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	x "golang.org/x/arch/x86/x86asm"
)

// The EVEX decoder against disassemblers and a processor, as
// vex_oracle_test.go has the VEX one: every map, implied prefix, opcode,
// EVEX.W, L'L and EVEX.b, each with registers and with memory of several
// shapes, and random R, X, B, R', V', vvvv, opmask, EVEX.z and ModRM.reg;
// the bits that have to be fixed wrong; other maps; and prefixes before
// EVEX. ROOMETTE_EVEX_BLOB=file writes them in slots of vexSlot bytes
// (TestEVEXOracleBlob), and TestEVEXOracle compares
//
//	ROOMETTE_EVEX_GNU   objdump -D -b binary -m i386:x86-64 -M intel file
//	ROOMETTE_EVEX_LLVM  llvm-objdump -d -M intel --no-show-raw-insn of an
//	                    object with the file as its .text
//	ROOMETTE_EVEX_HW    the output of testdata/vexprobe.c on a processor
//	                    with AVX-512 F, DQ, CD, BW and VL
func evexOracleCases() [][]byte {
	rng := rand.New(rand.NewPCG(11, 13))
	var cases [][]byte
	modrm := func(shape int, digit byte) []byte {
		switch shape {
		case 0: // registers
			return []byte{0xc0 | digit<<3 | byte(rng.IntN(8))}
		case 1: // [base]
			return []byte{digit<<3 | []byte{0, 1, 2, 3, 6, 7}[rng.IntN(6)]}
		case 2: // [base+index*scale+disp8]
			return []byte{0x44 | digit<<3, byte(rng.IntN(4))<<6 | byte(rng.IntN(8))<<3 | 2, byte(rng.IntN(256))}
		case 3: // [rip+disp32]
			return []byte{0x05 | digit<<3, byte(rng.IntN(256)), 0, 0, 0}
		default: // [base+disp32], a SIB byte without an index
			return []byte{0x84 | digit<<3, 0x20 | 3, byte(rng.IntN(256)), 0x01, 0, 0}
		}
	}
	evex := func(m, pp, op, w, ll, b byte, shape int) []byte {
		rxb, r2 := byte(rng.IntN(8)), byte(rng.IntN(4)/3)
		vvvv, v2 := byte(0), byte(rng.IntN(4)/3)
		if rng.IntN(2) == 0 {
			vvvv = byte(rng.IntN(16))
		}
		aaa, z := byte(0), byte(rng.IntN(4)/3)
		if rng.IntN(2) == 0 {
			aaa = byte(rng.IntN(8))
		}
		p0 := ^(rxb<<5|r2<<4)&0xf0 | m
		p1 := w<<7 | ^vvvv&15<<3 | 4 | pp
		p2 := z<<7 | ll<<5 | b<<4 | ^v2&1<<3 | aaa
		out := []byte{0x62, p0, p1, p2, op}
		out = append(out, modrm(shape, byte(rng.IntN(8)))...)
		return append(out, byte(rng.IntN(256)))
	}
	for m := byte(1); m <= 3; m++ {
		for pp := byte(0); pp < 4; pp++ {
			for op := 0; op < 256; op++ {
				for w := byte(0); w < 2; w++ {
					for ll := byte(0); ll < 4; ll++ {
						for b := byte(0); b < 2; b++ {
							for shape := range 5 {
								cases = append(cases, evex(m, pp, byte(op), w, ll, b, shape))
							}
						}
					}
				}
			}
		}
	}
	// Other maps, and the bits of P0 and P1 that are fixed, the wrong way.
	for range 4000 {
		b := evex([]byte{0, 4, 5, 6, 7}[rng.IntN(5)], byte(rng.IntN(4)), byte(rng.IntN(256)), byte(rng.IntN(2)), byte(rng.IntN(3)), 0, rng.IntN(5))
		cases = append(cases, b)
	}
	for range 4000 {
		b := evex(byte(1+rng.IntN(3)), byte(rng.IntN(4)), byte(rng.IntN(256)), byte(rng.IntN(2)), byte(rng.IntN(3)), 0, rng.IntN(5))
		if rng.IntN(2) == 0 {
			b[1] |= 8
		} else {
			b[2] &^= 4
		}
		cases = append(cases, b)
	}
	var valid [][]byte
	for _, b := range cases {
		if i, err := Decode(b); err == nil && i.Op != 0 && IsEVEX(&i) {
			valid = append(valid, b)
		}
	}
	for _, prefix := range [][]byte{{0x66}, {0xf2}, {0xf3}, {0xf0}, {0x40}, {0x48}, {0x67}, {0x64}, {0x65}, {0x2e}, {0x66, 0x67}, {0x67, 0x64}, {0x48, 0x64}} {
		for range 400 {
			b := valid[rng.IntN(len(valid))]
			cases = append(cases, append(append([]byte{}, prefix...), b...))
		}
	}
	return cases
}

func TestEVEXOracleBlob(t *testing.T) {
	out := os.Getenv("ROOMETTE_EVEX_BLOB")
	if out == "" {
		t.Skip("ROOMETTE_EVEX_BLOB names the file to write")
	}
	cases := evexOracleCases()
	blob := make([]byte, 0, len(cases)*vexSlot)
	for _, b := range cases {
		slot := make([]byte, vexSlot)
		for i := range slot {
			slot[i] = 0x90
		}
		copy(slot, b)
		if i, err := Decode(b); err == nil && i.Len > 0 {
			slot[i.Len], slot[i.Len+1] = 0x0f, 0x0b
		}
		blob = append(blob, slot...)
	}
	if err := os.WriteFile(out, blob, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d encodings", len(cases))
}

var (
	evexBraces   = regexp.MustCompile(`\s*\{[^}]*\}`)
	evexGNUBcst  = regexp.MustCompile(`(byte|word|dword|qword) bcst `)
	evexLLVMBcst = regexp.MustCompile(`(byte|word|dword|qword) ptr ([^,]*)\{1to\d+\}`)
	evexVPCMP    = regexp.MustCompile(`^vpcmp(eq|lt|le|false|neq|nlt|nle|true)(u?[bwdq]) (.*)$`)
)

// evexText is an instruction in Intel syntax the way normalizeIntel has
// it, with what EVEX adds to the operands after it, sorted: the opmask
// {kN}, {z}, {bN} for a broadcast of elements of N bytes, and {sae} or
// the rounding. VPCMP with a predicate of eight or less has its name.
func evexText(s string) string {
	// GNU says {evex} where VEX could have the instruction, and -bad of
	// a rounding that the instruction has no use for. LLVM comments.
	s, _, _ = strings.Cut(s, "#")
	s = strings.ReplaceAll(strings.ToLower(s), "{evex}", "")
	s = strings.ReplaceAll(s, "-bad}", "-sae}")
	var extra []string
	if m := evexGNUBcst.FindStringSubmatch(s); m != nil {
		extra = append(extra, fmt.Sprintf("{b%d}", map[string]int{"byte": 1, "word": 2, "dword": 4, "qword": 8}[m[1]]))
		s = strings.Replace(s, m[0], "", 1)
	}
	if m := evexLLVMBcst.FindStringSubmatch(s); m != nil {
		extra = append(extra, fmt.Sprintf("{b%d}", map[string]int{"byte": 1, "word": 2, "dword": 4, "qword": 8}[m[1]]))
		s = strings.Replace(s, m[0], m[2], 1)
	}
	for _, b := range evexBraces.FindAllString(s, -1) {
		b = strings.TrimSpace(b)
		if !strings.HasPrefix(b, "{1to") {
			extra = append(extra, b)
		}
	}
	s = evexBraces.ReplaceAllString(s, "")
	// LLVM puts the rounding as an operand of its own.
	s = strings.TrimSuffix(strings.TrimSpace(s), ",")
	s = strings.ReplaceAll(s, ",,", ",")
	s = normalizeIntel(s)
	op, args, _ := strings.Cut(s, " ")
	if op == "vmovss" || op == "vmovsd" {
		// GNU names the destination by L'L, which they ignore.
		s = op + " " + strings.NewReplacer("ymm", "xmm", "zmm", "xmm").Replace(args)
	}
	if strings.HasPrefix(op, "vpcmp") {
		if a := strings.Split(args, ","); len(a) == 4 && !evexVPCMP.MatchString(s) {
			if v, err := strconv.ParseUint(a[3], 16, 8); err == nil && v < 8 {
				pred := []string{"eq", "lt", "le", "false", "neq", "nlt", "nle", "true"}[v]
				s = "vpcmp" + pred + op[5:] + " " + strings.Join(a[:3], ",")
			}
		}
	}
	sort.Strings(extra)
	return strings.TrimSpace(s + " " + strings.Join(extra, ""))
}

// ourEVEXText is the decoder's instruction as evexText has it.
func ourEVEXText(i x.Inst) string {
	plain := i
	plain.Broadcast, plain.Zeroing, plain.SAE = false, false, false
	if r, ok := i.Args[1].(x.Reg); ok && r >= x.K0 && r <= x.K7 {
		// x86asm takes an opmask register second for the opmask, and
		// skips K0 there.
		copy(plain.Args[2:], i.Args[1:])
		plain.Args[1] = x.K0
	}
	var extra []string
	if k := evexMask(&i); k != 0 {
		extra = append(extra, fmt.Sprintf("{k%d}", k))
	}
	if i.Zeroing {
		extra = append(extra, "{z}")
	}
	if i.Broadcast {
		extra = append(extra, fmt.Sprintf("{b%d}", evexOf(&i).bcst))
	}
	if i.SAE {
		if i.Rounding < 0 {
			extra = append(extra, "{sae}")
		} else {
			extra = append(extra, "{"+[]string{"rn", "rd", "ru", "rz"}[i.Rounding]+"-sae}")
		}
	}
	return evexText(x.IntelSyntax(plain, 0, nil) + " " + strings.Join(extra, " "))
}

// Mnemonics of extensions of AVX-512 besides F, DQ, CD, BW and VL, and of
// those after it, that the processor or the disassemblers know: the
// decoder has to refuse them.
var evexLater = regexp.MustCompile(`^(vpermb|vpermt2b|vpermi2b|vpmultishiftqb|vpcompress[bw]|vpexpand[bw]|vpshld|vpshrd|vpdpb|vpdpw|vpmadd52|` +
	`vpopcnt|vpshufbitqmb|vcvtne2ps2bf16|vcvtneps2bf16|vdpbf16ps|vgf2p8|vaes|vpclmul|v4f|vp4dp|vexp2|vrcp28|vrsqrt28|vgatherpf|vscatterpf|` +
	`vp2intersect|vminmax|vmovw|vmovsh|vcvt[a-z0-9]*ph|vcvtph|vcvtsh|vcvt[a-z0-9]*bf|vcvt[a-z0-9]*hf8|vcvt[a-z0-9]*bf8|vcvtne|vfcmadd|vfmadd[a-z0-9]*(ph|sh|bf16) |` +
	`vfmsub[a-z0-9]*(ph|sh|bf16) |vfnm[a-z0-9]*(ph|sh|bf16) |vfmaddc|vfcmul|vfmul|vf[a-z0-9]*(ph|sh|bf16) |v[a-z0-9]*(ph|sh|bf16|pbf16|nepbf16) |vcomx|vucomx|vcomi[a-z]*sh|` +
	`vmpsadbw|vpdps|vsha|vsm|vbcst|vrndscale(ph|sh)|vgetexp(ph|sh)|vgetmant(ph|sh)|vreduce(ph|sh)|vscalef(ph|sh)|vfpclass(ph|sh)|vrcp(ph|sh)|vrsqrt(ph|sh)|vsqrt(ph|sh)|vmovrs|vcvttps2[a-z]*s |vcvttpd2[a-z]*s |vcvtts[sd]2u?sis )`)

// evexOurs is what evexLater takes for another extension and is not.
var evexOurs = regexp.MustCompile(`^(vcvtps2ph|vcvtph2ps) `)

// TestEVEXOracle compares. The processor says which bytes are an
// instruction and how long it is; the disassemblers what instruction, and
// which bytes are one where there is no processor's word.
func TestEVEXOracle(t *testing.T) {
	gnu, llvm, hw := os.Getenv("ROOMETTE_EVEX_GNU"), os.Getenv("ROOMETTE_EVEX_LLVM"), os.Getenv("ROOMETTE_EVEX_HW")
	if gnu == "" && llvm == "" && hw == "" {
		t.Skip("ROOMETTE_EVEX_GNU, ROOMETTE_EVEX_LLVM or ROOMETTE_EVEX_HW name what the oracles made of the slots")
	}
	cases := evexOracleCases()
	ours := make([]x.Inst, len(cases))
	ok := make([]bool, len(cases))
	for k, b := range cases {
		i, err := Decode(b)
		ours[k], ok[k] = i, err == nil && i.Op != 0
	}
	report := func(name string, problems map[string][]string) {
		keys := make([]string, 0, len(problems))
		total := 0
		for k, v := range problems {
			keys = append(keys, k)
			total += len(v)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := problems[k]
			t.Errorf("%s: %s: %d, e.g.\n  %s", name, k, len(v), strings.Join(v[:min(vexShow, len(v))], "\n  "))
		}
		t.Logf("%s: %d slots, %d differences", name, len(cases), total)
	}
	type oracle struct {
		name  string
		insts []oracleInst
	}
	var named []oracle
	for _, o := range []struct{ name, file string }{{"GNU objdump", gnu}, {"llvm-objdump", llvm}} {
		if o.file != "" {
			named = append(named, oracle{o.name, readObjdump(t, o.file, len(cases))})
		}
	}
	later := func(k int) bool {
		return slices.ContainsFunc(named, func(o oracle) bool {
			text := evexText(o.insts[k].text)
			return evexLater.MatchString(text) && !evexOurs.MatchString(text)
		})
	}
	// The processor's verdict on each slot: 1 that it is an instruction,
	// -1 that it is none.
	verdict := make([]int, len(cases))
	if hw != "" {
		lines, err := os.ReadFile(hw)
		if err != nil {
			t.Fatal(err)
		}
		problems := map[string][]string{}
		agree := 0
		for k, line := range strings.Split(strings.TrimSpace(string(lines)), "\n") {
			if k >= len(cases) {
				break
			}
			var sig, at int
			fmt.Sscan(line, &sig, &at)
			hexb := hex.EncodeToString(cases[k])
			undefined := sig == 4 && at == 0
			verdict[k] = 1
			if undefined {
				verdict[k] = -1
			}
			switch {
			case !ok[k] && undefined, !ok[k] && later(k):
				agree++
			case !ok[k]:
				key := fmt.Sprintf("the processor runs what we refuse (signal %d at %d)", sig, at)
				problems[key] = append(problems[key], hexb)
			case undefined:
				key := "the processor refuses: " + strings.Fields(ourEVEXText(ours[k]))[0]
				problems[key] = append(problems[key], hexb+"  "+ourEVEXText(ours[k]))
			case sig == 4 && at != ours[k].Len:
				key := "the processor's length differs: " + strings.Fields(ourEVEXText(ours[k]))[0]
				problems[key] = append(problems[key], fmt.Sprintf("%s  ours %d, theirs %d", hexb, ours[k].Len, at))
			default:
				agree++
			}
		}
		t.Logf("the processor agrees on %d of %d", agree, len(cases))
		report("processor", problems)
	}
	for _, o := range named {
		problems := map[string][]string{}
		agree := 0
		for k, b := range cases {
			their := o.insts[k]
			hexb := hex.EncodeToString(b)
			switch {
			case !ok[k] && (their.bad || verdict[k] < 0 || later(k)):
				agree++
			case ok[k] && their.bad && verdict[k] > 0:
				// The disassembler is stricter than the processor.
				agree++
			case !ok[k]:
				text := evexText(their.text)
				key := "they decode what we refuse: " + strings.Fields(text + " ")[0]
				problems[key] = append(problems[key], hexb+"  "+their.text)
			case their.bad:
				mine := ourEVEXText(ours[k])
				key := "we decode what they refuse: " + strings.Fields(mine)[0]
				problems[key] = append(problems[key], hexb+"  ours: "+mine)
			default:
				mine, theirs := vexAlias(ourEVEXText(ours[k])), vexAlias(evexText(their.text))
				if ours[k].Len != their.len {
					key := "length: " + strings.Fields(mine)[0]
					problems[key] = append(problems[key], fmt.Sprintf("%s  ours %d %s, theirs %d %s", hexb, ours[k].Len, mine, their.len, their.text))
				} else if !sameText(mine, theirs) {
					key := "operands: " + strings.Fields(mine)[0]
					problems[key] = append(problems[key], fmt.Sprintf("%s  ours %s, theirs %s (%s)", hexb, mine, theirs, their.text))
				} else {
					agree++
				}
			}
		}
		t.Logf("%s agrees on %d of %d", o.name, agree, len(cases))
		report(o.name, problems)
	}
}
