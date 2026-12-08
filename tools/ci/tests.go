package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// A status is how a test or a package ended on one host.
type status int

const (
	missing    status = iota // the host did not run it
	passed                   //
	skipped                  //
	failed                   //
	unfinished               // it began and never ended: its test binary crashed or ran out of time
)

var marks = [...]string{missing: "—", passed: "✅", skipped: "⏭️", failed: "❌", unfinished: "💥"}

func (s status) bad() bool { return s == failed || s == unfinished }

// An id names a test, or with no test its package.
type id struct{ pkg, test string }

// topLevel is whether the id is a package or a test that is not a subtest.
func (i id) topLevel() bool { return !strings.Contains(i.test, "/") }

type result struct {
	status  status
	elapsed float64
	output  []string
}

// A run is what go test -json printed on one host.
type run struct {
	name    string
	results map[id]*result
	order   []id
}

// event is a line of go test -json (cmd/test2json).
type event struct {
	Action     string
	Package    string
	ImportPath string // of build-output and build-fail
	Test       string
	Output     string
	Elapsed    float64
}

func load(name, path string) (*run, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := &run{name: name, results: map[id]*result{}}
	get := func(i id) *result {
		res := r.results[i]
		if res == nil {
			res = &result{}
			r.results[i] = res
			r.order = append(r.order, i)
		}
		return res
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var e event
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		pkg := e.Package
		if pkg == "" && e.ImportPath != "" {
			pkg = strings.Fields(e.ImportPath)[0]
		}
		if pkg == "" {
			continue
		}
		res := get(id{pkg, e.Test})
		switch e.Action {
		case "start", "run":
			res.status = unfinished
		case "output", "build-output":
			res.output = append(res.output, e.Output)
		case "pass":
			res.status, res.elapsed = passed, e.Elapsed
		case "skip":
			res.status, res.elapsed = skipped, e.Elapsed
		case "fail", "build-fail":
			res.status, res.elapsed = failed, e.Elapsed
		}
	}
	return r, sc.Err()
}

// tee copies go test -json from standard input to the file that it names,
// and prints what go test would have printed without -json: each
// package's result, and what each failed test printed, when it ends. A
// test that never ends, because its test binary crashed or ran out of
// time, has its output printed at the end.
func tee(args []string) error {
	if len(args) != 1 {
		return errors.New("tee: usage: tee FILE")
	}
	f, err := os.Create(args[0])
	if err != nil {
		return err
	}
	defer f.Close()
	pending := map[id][]string{}
	var order []id
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if _, err := f.Write(append(line, '\n')); err != nil {
			return err
		}
		var e event
		if json.Unmarshal(line, &e) != nil {
			fmt.Println(string(line))
			continue
		}
		if e.Test == "" {
			// The package's own lines: ok, FAIL, and build errors, but
			// not the PASS that go test prints only with -v.
			if (e.Action == "output" || e.Action == "build-output") && e.Output != "PASS\n" {
				fmt.Print(e.Output)
			}
			continue
		}
		i := id{e.Package, e.Test}
		switch e.Action {
		case "run":
			order = append(order, i)
		case "output":
			pending[i] = append(pending[i], e.Output)
		case "fail":
			fmt.Print(strings.Join(pending[i], ""))
			delete(pending, i)
		case "pass", "skip":
			delete(pending, i)
		}
	}
	for _, i := range order {
		if out, ok := pending[i]; ok {
			fmt.Printf("%s in %s never ended:\n%s", i.test, i.pkg, strings.Join(out, ""))
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return f.Close()
}

func (r *run) get(i id) status {
	if res := r.results[i]; res != nil {
		return res.status
	}
	return missing
}

// tests summarizes the results of go test -json of one host or of several,
// given as NAME=FILE, as Markdown: how many passed on each; the tests that
// failed or crashed on any, side by side; what changed from the results in
// -baseline, a directory of files named for the hosts as test.json files
// of the workflow are (linux-amd64.json for linux/amd64); how long each
// package took; and what each failure printed.
func tests(args []string) error {
	fs := flag.NewFlagSet("tests", flag.ExitOnError)
	baseline := fs.String("baseline", "", "a directory of earlier results to compare with, NAME.json with / in NAME as -")
	title := fs.String("title", "Tests", "the heading of the summary, or none if empty")
	summary := fs.String("summary", "", "a file to add the Markdown to, instead of standard output")
	annotations := fs.Bool("annotate", false, "print GitHub workflow commands for the failures")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return errors.New("tests: no NAME=FILE")
	}
	var runs, bases []*run
	for _, arg := range fs.Args() {
		name, path, ok := strings.Cut(arg, "=")
		if !ok {
			name, path = strings.TrimSuffix(filepath.Base(arg), ".json"), arg
		}
		r, err := load(name, path)
		if err != nil {
			return err
		}
		runs = append(runs, r)
		var base *run
		if *baseline != "" {
			if b, err := load(name, filepath.Join(*baseline, slug(name)+".json")); err == nil {
				base = b
			}
		}
		bases = append(bases, base)
	}
	w, done, err := markdown(*summary)
	if err != nil {
		return err
	}
	module := modulePath()
	short := func(pkg string) string {
		if module != "" && pkg == module {
			return "."
		}
		if rest, ok := strings.CutPrefix(pkg, module+"/"); ok && module != "" {
			return "./" + rest
		}
		return pkg
	}
	label := func(i id) string {
		if i.test == "" {
			return "`" + short(i.pkg) + "` (package)"
		}
		return "`" + i.test + "` in `" + short(i.pkg) + "`"
	}

	if *title != "" {
		fmt.Fprintf(w, "## %s\n\n", *title)
	}
	writeTotals(w, runs, bases)

	// Everything that any host ran, in the order of the first to run it.
	var all []id
	seen := map[id]bool{}
	for _, r := range runs {
		for _, i := range r.order {
			if !seen[i] {
				seen[i] = true
				all = append(all, i)
			}
		}
	}

	// What changed from the baseline, test by test.
	var annotated int
	for k, r := range runs {
		base := bases[k]
		if base == nil {
			continue
		}
		var broke, fixed []string
		for _, i := range r.order {
			if !i.topLevel() {
				continue
			}
			now, before := r.get(i), base.get(i)
			switch {
			case now.bad() && (before == passed || before == skipped):
				broke = append(broke, label(i))
				if *annotations && annotated < 10 {
					annotated++
					annotate("error", fmt.Sprintf("%s on %s now fails", testName(i), r.name), excerpt(r.results[i], 15))
				}
			case before.bad() && now == passed:
				fixed = append(fixed, label(i))
			}
		}
		if len(broke) > 0 {
			fmt.Fprintf(w, "**%s: %d failing that passed before:** %s\n\n", r.name, len(broke), strings.Join(broke, ", "))
		}
		if len(fixed) > 0 {
			fmt.Fprintf(w, "**%s: %d passing that failed before:** %s\n\n", r.name, len(fixed), strings.Join(fixed, ", "))
		}
	}

	// The failures, side by side. A package's row is there when its test
	// binary failed or crashed.
	var bad, differ []id
	for _, i := range all {
		if !i.topLevel() {
			continue
		}
		var states []status
		for _, r := range runs {
			states = append(states, r.get(i))
		}
		switch {
		case slices.ContainsFunc(states, status.bad):
			bad = append(bad, i)
		case i.test != "" && len(runs) > 1 && slices.ContainsFunc(states, func(s status) bool { return s != states[0] }):
			differ = append(differ, i)
		}
	}
	header := func() {
		fmt.Fprint(w, "| |")
		for _, r := range runs {
			fmt.Fprintf(w, " %s |", r.name)
		}
		fmt.Fprint(w, "\n| --- |"+strings.Repeat(" :-: |", len(runs))+"\n")
	}
	row := func(i id) {
		fmt.Fprintf(w, "| %s |", label(i))
		for _, r := range runs {
			fmt.Fprintf(w, " %s |", marks[r.get(i)])
		}
		fmt.Fprintln(w)
	}
	if len(bad) == 0 {
		fmt.Fprint(w, "No test failed.\n\n")
	} else {
		fmt.Fprintf(w, "### Failures\n\n✅ passed · ⏭️ skipped · ❌ failed · 💥 crashed or timed out · — not run\n\n")
		header()
		for _, i := range bad {
			row(i)
		}
		fmt.Fprintln(w)
		if *annotations && annotated == 0 {
			for _, r := range runs {
				for _, i := range bad {
					if res := r.results[i]; res != nil && res.status.bad() && annotated < 10 {
						annotated++
						annotate("error", fmt.Sprintf("%s fails on %s", testName(i), r.name), excerpt(res, 15))
					}
				}
			}
		}
	}
	if len(differ) > 0 {
		fmt.Fprintf(w, "<details><summary>Tests that do not run the same everywhere (%d)</summary>\n\n", len(differ))
		header()
		for _, i := range differ {
			row(i)
		}
		fmt.Fprint(w, "\n</details>\n\n")
	}

	writeTimes(w, runs, all, short)

	// What the failures printed, and why tests were skipped.
	budget := 400 << 10 // GitHub takes a summary of up to 1 MiB
	for _, r := range runs {
		var details strings.Builder
		n := 0
		for _, i := range r.order {
			res := r.results[i]
			if !res.status.bad() || !meaningful(res) {
				continue
			}
			if n++; n > 20 {
				break
			}
			fmt.Fprintf(&details, "<details><summary>%s %s</summary>\n\n```\n%s\n```\n</details>\n\n", marks[res.status], label(i), excerpt(res, 80))
		}
		if n > 0 && details.Len() < budget {
			budget -= details.Len()
			fmt.Fprintf(w, "### What failed on %s\n\n%s", r.name, details.String())
		}
	}
	for _, r := range runs {
		var skips []string
		for _, i := range r.order {
			if res := r.results[i]; i.test != "" && res.status == skipped && len(skips) < 100 {
				skips = append(skips, fmt.Sprintf("- %s: %s", label(i), reason(res)))
			}
		}
		if len(skips) > 0 {
			fmt.Fprintf(w, "<details><summary>Skipped on %s</summary>\n\n%s\n\n</details>\n\n", r.name, strings.Join(skips, "\n"))
		}
	}
	return done()
}

// writeTotals writes a table of how many packages and tests passed, failed
// and were skipped on each host, and with a baseline, how many failed then.
func writeTotals(w io.Writer, runs, bases []*run) {
	fmt.Fprint(w, "| |")
	for _, r := range runs {
		fmt.Fprintf(w, " %s |", r.name)
	}
	fmt.Fprint(w, "\n| --- |"+strings.Repeat(" --: |", len(runs))+"\n")
	count := func(r *run, packages bool, s status) int {
		n := 0
		for i, res := range r.results {
			if (i.test == "") == packages && res.status == s {
				n++
			}
		}
		return n
	}
	for _, line := range []struct {
		label    string
		packages bool
		status   status
	}{
		{"packages passed", true, passed},
		{"packages failed", true, failed},
		{"packages that crashed or timed out", true, unfinished},
		{"tests passed", false, passed},
		{"tests failed", false, failed},
		{"tests that crashed or timed out", false, unfinished},
		{"tests skipped", false, skipped},
	} {
		fmt.Fprintf(w, "| %s |", line.label)
		for k, r := range runs {
			n := count(r, line.packages, line.status)
			if bases[k] != nil && line.status != passed {
				fmt.Fprintf(w, " %d (before: %d) |", n, count(bases[k], line.packages, line.status))
			} else {
				fmt.Fprintf(w, " %d |", n)
			}
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w)
}

// writeTimes writes how long each package's tests took on each host.
func writeTimes(w io.Writer, runs []*run, all []id, short func(string) string) {
	fmt.Fprint(w, "<details><summary>Time of each package's tests, in seconds</summary>\n\n| |")
	for _, r := range runs {
		fmt.Fprintf(w, " %s |", r.name)
	}
	fmt.Fprint(w, "\n| --- |"+strings.Repeat(" --: |", len(runs))+"\n")
	for _, i := range all {
		if i.test != "" || !slices.ContainsFunc(runs, func(r *run) bool { s := r.get(i); return s == passed || s.bad() }) {
			continue
		}
		fmt.Fprintf(w, "| `%s` |", short(i.pkg))
		for _, r := range runs {
			res := r.results[i]
			switch {
			case res == nil || res.status == missing || res.status == skipped:
				fmt.Fprint(w, " — |")
			case res.status == unfinished:
				fmt.Fprint(w, " 💥 |")
			default:
				fmt.Fprintf(w, " %.1f |", res.elapsed)
			}
		}
		fmt.Fprintln(w)
	}
	fmt.Fprint(w, "\n</details>\n\n")
}

// trivial is whether a line of output says no more than the status does.
func trivial(line string) bool {
	line = strings.TrimSpace(line)
	for _, prefix := range []string{"=== ", "--- ", "PASS", "FAIL", "ok ", "exit status", "?   "} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return line == ""
}

// meaningful is whether the output says more than the status: a subtest's
// failure is printed by the subtest, not again by its parent.
func meaningful(res *result) bool {
	return slices.ContainsFunc(res.output, func(line string) bool { return !trivial(line) })
}

// excerpt is the last n lines of a result's output that say something.
func excerpt(res *result, n int) string {
	if res == nil {
		return ""
	}
	var lines []string
	for _, chunk := range res.output {
		for line := range strings.SplitSeq(strings.TrimRight(chunk, "\n"), "\n") {
			if !trivial(line) {
				if len(line) > 300 {
					line = line[:300] + "…"
				}
				lines = append(lines, strings.TrimRight(line, "\r"))
			}
		}
	}
	if len(lines) > n {
		lines = append([]string{fmt.Sprintf("… %d lines before", len(lines)-n)}, lines[len(lines)-n:]...)
	}
	return strings.ReplaceAll(strings.Join(lines, "\n"), "```", "'''")
}

// reason is what a skipped test said when it skipped.
func reason(res *result) string {
	for _, chunk := range res.output {
		if line := strings.TrimSpace(chunk); !trivial(line) {
			// "file_test.go:21: no native tier on this host"
			if _, rest, ok := strings.Cut(line, ": "); ok && strings.Contains(line[:len(line)-len(rest)], ".go:") {
				line = rest
			}
			return line
		}
	}
	return "no reason given"
}

func testName(i id) string {
	if i.test == "" {
		return i.pkg
	}
	return i.test
}

// slug is a host's name as a file's: linux-amd64 for linux/amd64.
func slug(name string) string { return strings.ReplaceAll(name, "/", "-") }

// modulePath is the path of the module in the current directory, or "".
func modulePath() string {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`)
		}
	}
	return ""
}
