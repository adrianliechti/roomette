package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConvert(t *testing.T) {
	in := `boot                      0.144 s
loop                      2.227 s
sha256                    0.444 s       45 MiB/s
4x tcp gateway down       1.667 s     2457 MiB/s
guest: simd-amd64-v4 dot failed
amd64-v4 dot                failed
  host memory             123 MiB
total                    11.144 s
`
	var out, log bytes.Buffer
	if err := convert(strings.NewReader(in), &out, &log, "arm64"); err == nil {
		t.Fatal("a failed workload was accepted")
	}
	for _, want := range []string{
		"BenchmarkGuest/arm64/boot 1 144000000 ns/op\n",
		"BenchmarkGuest/arm64/loop 1 2227000000 ns/op\n",
		"BenchmarkGuest/arm64/sha256 1 444000000 ns/op\n",
		"BenchmarkGuest/arm64/4x_tcp_gateway_down 1 1667000000 ns/op\n",
		"BenchmarkGuest/arm64/total 1 11144000000 ns/op\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
	if n := strings.Count(out.String(), "Benchmark"); n != 5 {
		t.Errorf("%d results, want 5:\n%s", n, out.String())
	}
	if want := "Guest/arm64/amd64-v4_dot failed"; !strings.Contains(log.String(), want) {
		t.Errorf("no %q in the log:\n%s", want, log.String())
	}
	if err := convert(strings.NewReader("panic: boom\n"), &out, &log, ""); err == nil {
		t.Error("no error for output without timings")
	}
	if err := convert(strings.NewReader("boot 0.100 s\ntotal 0.200 s\n"), &out, &log, ""); err == nil {
		t.Error("boot and total were accepted without any completed workloads")
	}
	if err := convert(strings.NewReader("loop 0.250 s\n"), &out, &log, ""); err != nil {
		t.Fatal(err)
	}
}

// benchstat is what benchstat printed for two files labelled base and head.
const benchstat = `goos: linux
goarch: amd64
pkg: github.com/adrianliechti/roomette/examples/bench
cpu: Intel(R) Xeon(R) Processor
                           │     base     │                 head                 │
                           │    sec/op    │    sec/op     vs base                │
Guest/arm64/loop              2.227 ± 1%    2.672 ± 2%  +19.98% (p=0.002 n=6)
Guest/arm64/sort              454.0m ± 2%   452.0m ± 1%        ~ (p=0.485 n=6)
Guest/arm64/gzip              392.0m ± 1%   290.0m ± 3%  -26.02% (p=0.002 n=6)
Guest/arm64/sha256            442.0m ± 1%   450.0m ± 1%   +1.81% (p=0.026 n=6)
Guest/arm64/boot              106.0m ± 9%   140.0m ± 9%  +32.08% (p=0.065 n=6)
geomean                       555.1m        560.2m        +0.92%

                           │      base       │                 head                  │
                           │       B/s       │      B/s       vs base                │
KernelCompile/64-4            113.3Mi ± 1%    90.00Mi ± 1%  -20.57% (p=0.002 n=6)
KernelCompile/32-4            109.6Mi ± 1%    130.0Mi ± 1%  +18.61% (p=0.002 n=6)

                           │     base      │                head                 │
                           │  code-bytes   │  code-bytes   vs base               │
KernelCompile/64-4            12.06M ± 0%     13.50M ± 0%  +11.94% (p=0.002 n=6)
`

func TestParseChanges(t *testing.T) {
	slower, faster := parseChanges(benchstat, 10, 0.05)
	names := func(ds []delta) string {
		var s []string
		for _, d := range ds {
			s = append(s, d.name+" "+d.unit)
		}
		return strings.Join(s, ", ")
	}
	// Not sort (insignificant), sha256 (below the threshold), boot (p
	// above 0.05) or the code's size (neither better nor worse).
	if got, want := names(slower), "Guest/arm64/loop sec/op, KernelCompile/64-4 B/s"; got != want {
		t.Errorf("slower: %s, want %s", got, want)
	}
	if got, want := names(faster), "Guest/arm64/gzip sec/op, KernelCompile/32-4 B/s"; got != want {
		t.Errorf("faster: %s, want %s", got, want)
	}
	// p=0.002 passes an alpha of 0.01; sha256's p=0.026 would not.
	if slower, _ := parseChanges(benchstat, 1, 0.01); names(slower) != "Guest/arm64/loop sec/op, KernelCompile/64-4 B/s" {
		t.Errorf("slower with alpha 0.01: %s", names(slower))
	}
}

func TestLoad(t *testing.T) {
	// A test that fails in a subtest, one that skips, one that crashes the
	// test binary, and one that never ran because of that.
	events := `{"Action":"start","Package":"example.com/p"}
{"Action":"run","Package":"example.com/p","Test":"TestOK"}
{"Action":"pass","Package":"example.com/p","Test":"TestOK","Elapsed":0.5}
{"Action":"run","Package":"example.com/p","Test":"TestSkip"}
{"Action":"output","Package":"example.com/p","Test":"TestSkip","Output":"    x_test.go:9: no native tier on this host\n"}
{"Action":"output","Package":"example.com/p","Test":"TestSkip","Output":"--- SKIP: TestSkip (0.00s)\n"}
{"Action":"skip","Package":"example.com/p","Test":"TestSkip"}
{"Action":"run","Package":"example.com/p","Test":"TestFail"}
{"Action":"run","Package":"example.com/p","Test":"TestFail/sub"}
{"Action":"output","Package":"example.com/p","Test":"TestFail/sub","Output":"    x_test.go:12: guest halted\n"}
{"Action":"fail","Package":"example.com/p","Test":"TestFail/sub"}
{"Action":"fail","Package":"example.com/p","Test":"TestFail"}
{"Action":"run","Package":"example.com/p","Test":"TestCrash"}
{"Action":"output","Package":"example.com/p","Test":"TestCrash","Output":"fatal error: unexpected signal\n"}
{"Action":"output","Package":"example.com/p","Output":"FAIL\texample.com/p\t1.0s\n"}
{"Action":"fail","Package":"example.com/p","Elapsed":1}
not JSON
{"ImportPath":"example.com/q [example.com/q.test]","Action":"build-output","Output":"q_test.go:3:1: syntax error\n"}
{"ImportPath":"example.com/q [example.com/q.test]","Action":"build-fail"}
`
	path := filepath.Join(t.TempDir(), "test.json")
	if err := os.WriteFile(path, []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := load("linux/amd64", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id   id
		want status
	}{
		{id{"example.com/p", ""}, failed},
		{id{"example.com/p", "TestOK"}, passed},
		{id{"example.com/p", "TestSkip"}, skipped},
		{id{"example.com/p", "TestFail"}, failed},
		{id{"example.com/p", "TestFail/sub"}, failed},
		{id{"example.com/p", "TestCrash"}, unfinished},
		{id{"example.com/p", "TestAfter"}, missing},
		{id{"example.com/q", ""}, failed},
	} {
		if got := r.get(c.id); got != c.want {
			t.Errorf("%v: %s, want %s", c.id, marks[got], marks[c.want])
		}
	}
	if got := reason(r.results[id{"example.com/p", "TestSkip"}]); got != "no native tier on this host" {
		t.Errorf("reason %q", got)
	}
	if got := excerpt(r.results[id{"example.com/p", "TestCrash"}], 5); got != "fatal error: unexpected signal" {
		t.Errorf("excerpt %q", got)
	}
	if meaningful(r.results[id{"example.com/p", "TestFail"}]) {
		t.Error("the parent of a failed subtest says more than that it failed")
	}
}
