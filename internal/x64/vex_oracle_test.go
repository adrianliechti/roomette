package x64

import (
	"bufio"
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

// The VEX decoder against disassemblers and a processor. vexOracleCases
// makes a few hundred thousand encodings: every map, implied prefix,
// opcode, VEX.W and VEX.L, each with registers and with memory of several
// shapes, every ModRM.reg, used and unused VEX.vvvv, and the prefixes that
// may and may not come before VEX. They are put 32 bytes apart, padded
// with NOPs, so that a disassembler that takes one for something else is
// back in step at the next.
//
// ROOMETTE_VEX_BLOB=file writes them (TestVEXOracleBlob). The tools that
// judge them write what they make of them, and TestVEXOracle compares:
//
//	ROOMETTE_VEX_GNU   objdump -D -b binary -m i386:x86-64 -M intel file
//	ROOMETTE_VEX_LLVM  llvm-objdump -d -M intel --no-show-raw-insn of an
//	                   object with the file as its .text
//	ROOMETTE_VEX_HW    the output of testdata/vexprobe.c on an x86-64 processor
//	                   with AVX2, FMA and F16C: for each slot the signal
//	                   that it raised and where
const vexSlot = 32

// vexShow is how many examples of a difference TestVEXOracle shows.
var vexShow, _ = strconv.Atoi(cmpOr(os.Getenv("ROOMETTE_VEX_SHOW"), "4"))

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func vexOracleCases() [][]byte {
	rng := rand.New(rand.NewPCG(5, 7))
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
	for m := byte(1); m <= 3; m++ {
		for pp := byte(0); pp < 4; pp++ {
			for op := 0; op < 256; op++ {
				for w := byte(0); w < 2; w++ {
					for l := byte(0); l < 2; l++ {
						for digit := byte(0); digit < 8; digit++ {
							for shape := range 5 {
								vvvv := byte(0)
								if rng.IntN(3) == 0 {
									vvvv = byte(1 + rng.IntN(15))
								}
								rxb := byte(rng.IntN(8))
								b := []byte{0xc4, ^rxb<<5 | m, w<<7 | ^vvvv&15<<3 | l<<2 | pp}
								if m == 1 && w == 0 && rxb&3 == 0 && rng.IntN(2) == 0 {
									b = []byte{0xc5, ^rxb<<5&0x80 | ^vvvv&15<<3 | l<<2 | pp}
								}
								b = append(b, byte(op))
								b = append(b, modrm(shape, digit)...)
								b = append(b, byte(rng.IntN(256)))
								cases = append(cases, b)
							}
						}
					}
				}
			}
		}
	}
	// Prefixes in front of instructions that are valid without them.
	var valid [][]byte
	for _, b := range cases {
		if i, err := Decode(b); err == nil && i.Op != 0 && IsVEX(&i) {
			valid = append(valid, b)
		}
	}
	for _, prefix := range [][]byte{{0x66}, {0xf2}, {0xf3}, {0xf0}, {0x40}, {0x48}, {0x41}, {0x67}, {0x64}, {0x65},
		{0x2e}, {0x3e}, {0x26}, {0x36}, {0x66, 0x67}, {0x67, 0x64}, {0x48, 0x64}, {0x64, 0x48}, {0x40, 0x67}} {
		for range 400 {
			b := valid[rng.IntN(len(valid))]
			cases = append(cases, append(append([]byte{}, prefix...), b...))
		}
	}
	return cases
}

func TestVEXOracleBlob(t *testing.T) {
	out := os.Getenv("ROOMETTE_VEX_BLOB")
	if out == "" {
		t.Skip("ROOMETTE_VEX_BLOB names the file to write")
	}
	cases := vexOracleCases()
	blob := make([]byte, 0, len(cases)*vexSlot)
	for _, b := range cases {
		slot := make([]byte, vexSlot)
		for i := range slot {
			slot[i] = 0x90
		}
		copy(slot, b)
		// The processor runs into a UD2 where the decoder says that the
		// instruction ends.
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

// An oracleInst is what a disassembler made of the bytes at a slot.
type oracleInst struct {
	bad  bool
	len  int
	text string
}

// readObjdump reads the disassembly of the slots: the lines whose address
// starts a slot. GNU objdump and llvm-objdump print an address, a colon,
// the bytes (GNU) and the instruction.
func readObjdump(t *testing.T, name string, slots int) []oracleInst {
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := make([]oracleInst, slots)
	line := regexp.MustCompile(`^\s*([0-9a-f]+):\s*((?:[0-9a-f]{2} )*)\s*(.*)$`)
	type entry struct {
		at   int
		text string
	}
	var all []entry
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 1<<20), 1<<20)
	for s.Scan() {
		m := line.FindStringSubmatch(s.Text())
		if m == nil {
			continue
		}
		at, err := strconv.ParseInt(m[1], 16, 64)
		if err != nil {
			continue
		}
		text := strings.TrimSpace(m[3])
		if text == "" && len(all) > 0 && m[2] != "" {
			// GNU objdump goes on with the bytes of a long instruction
			// on another line.
			continue
		}
		all = append(all, entry{int(at), text})
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	for k, e := range all {
		if e.at%vexSlot != 0 || e.at/vexSlot >= slots {
			continue
		}
		o := oracleInst{text: e.text}
		if k+1 < len(all) {
			o.len = all[k+1].at - e.at
		}
		o.bad = strings.Contains(e.text, "(bad)") || strings.Contains(e.text, "<unknown>") || e.text == "" ||
			isPrefixName(e.text)
		out[e.at/vexSlot] = o
	}
	return out
}

// isPrefixName reports whether a disassembler printed a prefix by itself:
// what it could not make an instruction of.
func isPrefixName(s string) bool {
	if strings.ContainsAny(s, " \t") {
		return false
	}
	s = strings.ToLower(s)
	switch s {
	case "data16", "addr32", "lock", "repz", "repnz", "rep", "fs", "gs", "cs", "ds", "es", "ss", "bnd", "notrack":
		return true
	}
	return strings.HasPrefix(s, "rex")
}

// normalize turns a disassembler's Intel syntax and x86asm's into one
// form: lower case, no size of a register operand's memory, the operands
// separated by commas without spaces, and a memory operand as base, index
// and scale, and displacement.
func normalizeIntel(s string) string {
	s = strings.ToLower(s)
	if i := strings.Index(s, "#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.Index(s, "<"); i >= 0 {
		s = s[:i]
	}
	s = strings.Join(strings.Fields(s), " ")
	for _, seg := range []string{"cs:", "ds:", "es:", "ss:"} {
		s = strings.ReplaceAll(s, seg, "")
	}
	fields := strings.SplitN(s, " ", 2)
	op := fields[0]
	for len(fields) == 2 && (op == "fs" || op == "gs" || op == "ds" || op == "cs" || op == "es" || op == "ss" || op == "addr32" || op == "addr16" || op == "notrack") {
		fields = strings.SplitN(strings.TrimSpace(fields[1]), " ", 2)
		op = fields[0]
	}
	if len(fields) == 1 {
		return op
	}
	args := strings.Split(fields[1], ",")
	for i, a := range args {
		a = strings.TrimSpace(a)
		a = strings.ReplaceAll(a, " ptr ", " ")
		a = strings.ReplaceAll(a, "ptr ", "")
		for _, size := range []string{"xmmword ", "ymmword ", "zmmword ", "qword ", "dword ", "word ", "byte ", "oword "} {
			a = strings.TrimPrefix(a, size)
		}
		if j := strings.Index(a, "["); j >= 0 {
			seg := a[:j]
			a = seg + normalizeMem(a[j+1:strings.Index(a, "]")])
		}
		if strings.HasPrefix(a, "0x") {
			if v, err := strconv.ParseUint(a[2:], 16, 64); err == nil {
				a = strconv.FormatUint(v&0xff, 16)
			}
		}
		args[i] = a
	}
	// The predicates of VCMP, which disassemblers name.
	if strings.HasPrefix(op, "vcmp") && len(op) > 6 {
		suffix := op[len(op)-2:]
		if k := slices.Index(cmpPredicates, op[4:len(op)-2]); k >= 0 {
			op = "vcmp" + suffix
			args = append(args, strconv.FormatUint(uint64(k), 16))
		}
	}
	if strings.HasPrefix(op, "vcmp") && len(args) == 4 {
		if v, err := strconv.ParseUint(args[3], 16, 8); err == nil {
			args[3] = strconv.FormatUint(v&31, 16)
		}
	}
	return op + " " + strings.Join(args, ",")
}

var cmpPredicates = []string{"eq", "lt", "le", "unord", "neq", "nlt", "nle", "ord", "eq_uq", "nge", "ngt", "false", "neq_oq", "ge", "gt", "true",
	"eq_os", "lt_oq", "le_oq", "unord_s", "neq_us", "nlt_uq", "nle_uq", "ord_s", "eq_us", "nge_uq", "ngt_uq", "false_os", "neq_os", "ge_oq", "gt_oq", "true_us"}

func normalizeMem(m string) string {
	m = strings.ReplaceAll(m, " ", "")
	m = strings.ReplaceAll(m, "-", "+-")
	var base, index string
	scale := 1
	var disp int64
	for _, part := range strings.Split(m, "+") {
		if part == "" {
			continue
		}
		switch {
		case strings.Contains(part, "*"):
			f := strings.Split(part, "*")
			if _, err := strconv.Atoi(f[0]); err == nil {
				f[0], f[1] = f[1], f[0]
			}
			index = f[0]
			scale, _ = strconv.Atoi(f[1])
			if index == "riz" || index == "eiz" {
				index = ""
			}
		case strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "-0x") || part[0] >= '0' && part[0] <= '9' || part[0] == '-':
			v, err := strconv.ParseInt(strings.Replace(part, "0x", "", 1), 16, 64)
			if err != nil {
				uv, _ := strconv.ParseUint(strings.Replace(part, "0x", "", 1), 16, 64)
				v = int64(uv)
			}
			disp += v
		case strings.HasPrefix(part, "reg("), part == "riz", part == "eiz":
		default:
			if base == "" {
				base = part
			} else {
				index = part
			}
		}
	}
	if index == "" {
		scale = 1
	}
	if base == "eip" {
		base = "rip"
	}
	return fmt.Sprintf("[%s|%s*%d|%#x]", base, index, scale, uint32(disp))
}

// ourIntel is the decoder's Intel syntax, the way normalizeIntel has it.
func ourIntel(i x.Inst) string {
	if i.Op >= OpANDN {
		return "bmi"
	}
	return normalizeIntel(x.IntelSyntax(i, 0, nil))
}

// vexAlias is what a disassembler calls instructions that the decoder
// calls otherwise.
func vexAlias(s string) string {
	op, rest, _ := strings.Cut(s, " ")
	switch op {
	case "vpcmpestriq", "vpcmpestrmq", "vpcmpestri64", "vpcmpestrm64":
		op = op[:10]
	case "vcvtpd2psx", "vcvtpd2psy", "vcvtpd2dqx", "vcvtpd2dqy", "vcvttpd2dqx", "vcvttpd2dqy":
		op = op[:len(op)-1]
	}
	// A general register that VEX.W makes 64 bits wide where the
	// instruction ignores it.
	return op + " " + rest
}

func gprNumber(r string) (int, bool) {
	names := [...][4]string{{"al", "ax", "eax", "rax"}, {"cl", "cx", "ecx", "rcx"}, {"dl", "dx", "edx", "rdx"}, {"bl", "bx", "ebx", "rbx"},
		{"spl", "sp", "esp", "rsp"}, {"bpl", "bp", "ebp", "rbp"}, {"sil", "si", "esi", "rsi"}, {"dil", "di", "edi", "rdi"}}
	for n, set := range names {
		for _, s := range set {
			if r == s {
				return n, true
			}
		}
	}
	if strings.HasPrefix(r, "r") && len(r) >= 2 {
		t := strings.TrimRight(r[1:], "dwbl")
		if n, err := strconv.Atoi(t); err == nil && n >= 8 && n < 16 {
			return n, true
		}
	}
	return 0, false
}

// sameText compares two normalized instructions, taking general
// registers of different widths for one where an instruction ignores
// VEX.W.
func sameText(a, b string) bool {
	if a == b {
		return true
	}
	ao, ar, _ := strings.Cut(a, " ")
	bo, br, _ := strings.Cut(b, " ")
	if ao != bo {
		return false
	}
	as, bs := strings.Split(ar, ","), strings.Split(br, ",")
	if len(as) != len(bs) {
		return false
	}
	for i := range as {
		if as[i] == bs[i] {
			continue
		}
		na, oka := gprNumber(as[i])
		nb, okb := gprNumber(bs[i])
		if !oka || !okb || na != nb {
			return false
		}
	}
	return true
}

// Mnemonics that the disassemblers know behind VEX and x86-64-v4 does not
// have: AES, PCLMULQDQ, GFNI, VNNI, IFMA, AMX and later extensions. The
// decoder has to refuse them.
var vexLater = regexp.MustCompile(`^(\{vex\} |vfn?m(addsub|subadd|add|sub)(ps|pd|ss|sd) |vpermil2p|vaes|vpclmul|vgf2p8|vpdp|vpmadd52|tile|tt|ldtilecfg|sttilecfg|tdp|tcmmi|tcmmr|ttdp|tmmul|tcvt|vbcstne|vcvtne|vsha512|vsm3|vsm4|cmp[a-z]*xadd|vpdpb|vpdpw|vmovrs|t2rpntlvw|tileload|tconj|ttransp|vcvtbiasph|vcvt2ph|vminmax|vmovw|vcvtph2bf8|ttmmul|urdmsr|uwrmsr|pbndkb|wrmsrns|rdmsrlist|wrmsrlist|vpermb|vpermw|tzcnti)`)

func TestVEXOracle(t *testing.T) {
	gnu, llvm, hw := os.Getenv("ROOMETTE_VEX_GNU"), os.Getenv("ROOMETTE_VEX_LLVM"), os.Getenv("ROOMETTE_VEX_HW")
	if gnu == "" && llvm == "" && hw == "" {
		t.Skip("ROOMETTE_VEX_GNU, ROOMETTE_VEX_LLVM or ROOMETTE_VEX_HW name what the oracles made of the slots")
	}
	cases := vexOracleCases()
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
	for _, oracle := range []struct{ name, file string }{{"GNU objdump", gnu}, {"llvm-objdump", llvm}} {
		if oracle.file == "" {
			continue
		}
		theirs := readObjdump(t, oracle.file, len(cases))
		problems := map[string][]string{}
		agree := 0
		for k, b := range cases {
			o := theirs[k]
			hexb := hex.EncodeToString(b)
			switch {
			case !ok[k] && o.bad:
				agree++
			case !ok[k] && !o.bad:
				text := normalizeIntel(o.text)
				if vexLater.MatchString(text) {
					agree++
					continue
				}
				key := "they decode what we refuse: " + strings.Fields(text + " ")[0]
				problems[key] = append(problems[key], hexb+"  "+o.text)
			case ok[k] && o.bad:
				key := "we decode what they refuse: " + ourIntel(ours[k])[:strings.IndexByte(ourIntel(ours[k])+" ", ' ')]
				problems[key] = append(problems[key], hexb+"  ours: "+x.IntelSyntax(ours[k], 0, nil))
			default:
				mine, their := vexAlias(ourIntel(ours[k])), vexAlias(normalizeIntel(o.text))
				bmi := ours[k].Op >= OpANDN
				if ours[k].Len != o.len {
					key := "length: " + strings.Fields(mine)[0]
					problems[key] = append(problems[key], fmt.Sprintf("%s  ours %d %s, theirs %d %s", hexb, ours[k].Len, mine, o.len, o.text))
				} else if !bmi && !sameText(mine, their) {
					key := "operands: " + strings.Fields(mine)[0]
					problems[key] = append(problems[key], fmt.Sprintf("%s  ours %s, theirs %s (%s)", hexb, mine, their, o.text))
				} else {
					agree++
				}
			}
		}
		t.Logf("%s agrees on %d of %d", oracle.name, agree, len(cases))
		report(oracle.name, problems)
	}
	// What LLVM calls the instructions that the processor runs and the
	// decoder refuses: they have to be of extensions after x86-64-v3.
	var named [][]oracleInst
	for _, file := range []string{gnu, llvm} {
		if file != "" {
			named = append(named, readObjdump(t, file, len(cases)))
		}
	}
	later := func(k int) bool {
		for _, n := range named {
			if vexLater.MatchString(normalizeIntel(n[k].text)) {
				return true
			}
		}
		return false
	}
	if hw != "" {
		// One line per slot: the signal (4 SIGILL, 11 SIGSEGV, 7 SIGBUS,
		// 8 SIGFPE, 5 SIGTRAP) and the offset in the slot where it came
		// from.
		f, err := os.Open(hw)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		s := bufio.NewScanner(f)
		problems := map[string][]string{}
		agree := 0
		for k := 0; s.Scan() && k < len(cases); k++ {
			var sig, at int
			fmt.Sscan(s.Text(), &sig, &at)
			hexb := hex.EncodeToString(cases[k])
			undefined := sig == 4 && at == 0
			switch {
			case !ok[k] && undefined:
				agree++
			case !ok[k] && later(k):
				agree++
			case !ok[k]:
				key := fmt.Sprintf("the processor runs what we refuse (signal %d at %d)", sig, at)
				problems[key] = append(problems[key], hexb)
			case undefined:
				key := "the processor refuses: " + strings.Fields(ourIntel(ours[k]))[0]
				problems[key] = append(problems[key], hexb+"  "+x.IntelSyntax(ours[k], 0, nil))
			case sig == 4 && at != ours[k].Len:
				key := "the processor's length differs: " + strings.Fields(ourIntel(ours[k]))[0]
				problems[key] = append(problems[key], fmt.Sprintf("%s  ours %d, theirs %d", hexb, ours[k].Len, at))
			default:
				agree++
			}
		}
		if err := s.Err(); err != nil {
			t.Fatal(err)
		}
		t.Logf("the processor agrees on %d of %d", agree, len(cases))
		report("processor", problems)
	}
}
