package main

import (
	"bufio"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

var (
	// "sha256                    0.444 s       45 MiB/s", as examples/bench
	// prints a workload's time.
	timing = regexp.MustCompile(`^(\S.*?)\s+(\d+(?:\.\d+)?) s(?:\s+\d+ MiB/s)?$`)
	// "loop                        failed"
	failure = regexp.MustCompile(`^(\S.*?)\s+failed$`)
)

// bench reads what examples/bench printed and writes each workload's time
// as the result of a Go benchmark, which benchstat reads: with -prefix
// arm64, "sha256  0.444 s  45 MiB/s" is "BenchmarkGuest/arm64/sha256 1
// 444000000 ns/op". It says on standard error which workloads failed and
// what the guest printed besides.
func bench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	prefix := fs.String("prefix", "", "what the workloads' names begin with, such as the guest's architecture")
	fs.Parse(args)
	return convert(os.Stdin, os.Stdout, os.Stderr, *prefix)
}

func convert(in io.Reader, out, log io.Writer, prefix string) error {
	name := func(s string) string {
		s = strings.Join(strings.Fields(s), "_")
		if prefix != "" {
			s = prefix + "/" + s
		}
		return "Guest/" + s
	}
	w := bufio.NewWriter(out)
	fmt.Fprintf(w, "goos: %s\ngoarch: %s\npkg: github.com/adrianliechti/roomette/examples/bench\n", runtime.GOOS, runtime.GOARCH)
	if model := cpuModel(); model != "" {
		fmt.Fprintf(w, "cpu: %s\n", model)
	}
	n, failed := 0, 0
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r ")
		if m := timing.FindStringSubmatch(line); m != nil {
			seconds, _ := strconv.ParseFloat(m[2], 64)
			fmt.Fprintf(w, "Benchmark%s 1 %.0f ns/op\n", name(m[1]), seconds*1e9)
			if m[1] != "boot" && m[1] != "total" {
				n++
			}
		} else if strings.HasPrefix(line, "guest: ") {
			fmt.Fprintln(log, line)
		} else if m := failure.FindStringSubmatch(line); m != nil {
			fmt.Fprintf(log, "%s failed\n", name(m[1]))
			failed++
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if failed != 0 {
		return fmt.Errorf("bench: %d workload(s) failed", failed)
	}
	if n == 0 {
		return errors.New("bench: no workload timings in the input")
	}
	return nil
}

// "+12.34% (p=0.008 n=6)": a change that benchstat found significant.
var change = regexp.MustCompile(`([+-]\d+(?:\.\d+)?)% \(p=(\d+(?:\.\d+)?) n=`)

// A delta is a benchmark's change between base and head.
type delta struct {
	name, unit string
	percent, p float64
}

// changes reads what benchstat printed for base and head and lists the
// benchmarks that got slower or faster by at least -threshold percent with
// a p-value below -alpha, as Markdown, and with -annotate the slower ones
// as warnings on GitHub. Alpha is 0.01 rather than benchstat's 0.05: a
// host has some 130 benchmarks, and two runs of the same code had one of
// them differ by more than 10 % with p < 0.05.
func changes(args []string) error {
	fs := flag.NewFlagSet("changes", flag.ExitOnError)
	threshold := fs.Float64("threshold", 10, "the smallest change in percent to list")
	alpha := fs.Float64("alpha", 0.01, "the largest p-value of a change to list")
	title := fs.String("title", "", "a name for the comparison, such as the host's")
	summary := fs.String("summary", "", "a file to add the Markdown to, instead of standard output")
	annotations := fs.Bool("annotate", false, "print GitHub workflow commands for the slowdowns")
	fs.Parse(args)
	var slower, faster []delta
	for _, path := range fs.Args() {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		s, f := parseChanges(string(data), *threshold, *alpha)
		slower, faster = append(slower, s...), append(faster, f...)
	}
	w, done, err := markdown(*summary)
	if err != nil {
		return err
	}
	by := func(a, b delta) int { return cmp.Compare(math.Abs(b.percent), math.Abs(a.percent)) }
	slices.SortStableFunc(slower, by)
	slices.SortStableFunc(faster, by)
	list := func(heading string, ds []delta) {
		if len(ds) == 0 {
			return
		}
		fmt.Fprintf(w, "**%s** by %g %% or more with p < %g (%d):\n\n| benchmark | unit | change | p |\n| --- | --- | --: | --: |\n", heading, *threshold, *alpha, len(ds))
		for _, d := range ds {
			fmt.Fprintf(w, "| `%s` | %s | %+.1f %% | %.3f |\n", d.name, d.unit, d.percent, d.p)
		}
		fmt.Fprintln(w)
	}
	if len(slower)+len(faster) == 0 {
		fmt.Fprintf(w, "No benchmark changed by %g %% or more with p < %g.\n\n", *threshold, *alpha)
	}
	list("Slower", slower)
	list("Faster", faster)
	if *annotations {
		for k, d := range slower {
			if k == 10 {
				break
			}
			where := ""
			if *title != "" {
				where = " on " + *title
			}
			annotate("warning", "Slower"+where, fmt.Sprintf("%s: %+.1f %% %s (p=%.3f)", d.name, d.percent, d.unit, d.p))
		}
	}
	return done()
}

// parseChanges finds benchstat's changes of at least threshold percent
// with a p-value below alpha in its text table, whose sections each have a unit: those of
// time per operation are worse for a rise, those of a rate for a fall, and
// others, such as code-bytes, neither.
func parseChanges(text string, threshold, alpha float64) (slower, faster []delta) {
	unit, better := "", 0
	for line := range strings.SplitSeq(text, "\n") {
		if strings.Contains(line, "vs base") {
			// "│ sec/op │ sec/op vs base │"
			fields := strings.FieldsFunc(line, func(r rune) bool { return r == '│' || r == ' ' || r == '\t' })
			if i := slices.Index(fields, "vs"); i > 0 {
				unit = fields[i-1]
			}
			switch {
			case strings.HasSuffix(unit, "/op") || strings.HasPrefix(unit, "sec/") || strings.HasPrefix(unit, "ns/"):
				better = -1
			case strings.HasSuffix(unit, "/s"):
				better = 1
			default:
				better = 0
			}
			continue
		}
		m := change.FindStringSubmatch(line)
		if m == nil || better == 0 {
			continue
		}
		percent, _ := strconv.ParseFloat(m[1], 64)
		p, _ := strconv.ParseFloat(m[2], 64)
		if math.Abs(percent) < threshold || p >= alpha {
			continue
		}
		d := delta{name: strings.Fields(line)[0], unit: unit, percent: percent, p: p}
		if percent*float64(better) < 0 {
			slower = append(slower, d)
		} else {
			faster = append(faster, d)
		}
	}
	return slower, faster
}
