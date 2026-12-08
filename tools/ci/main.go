// CI turns what the workflows in .github/workflows produce into what they
// print: a line that names the host, the output of go test -json as go
// test prints it, the results of several hosts side by side, the timings
// of examples/bench as Go benchmark results, and the changes that
// benchstat finds between two commits.
//
//	go run ./tools/ci host
//	go test -json ./... | go run ./tools/ci tee test.json
//	go run ./tools/ci tests [-baseline DIR] [-annotate] linux/amd64=test.json ...
//	go run ./tools/ci bench -prefix arm64 < bench.txt >> results.txt
//	go run ./tools/ci changes [-threshold 10] [-annotate] benchstat.txt ...
//
// Markdown goes to standard output, or is added to the file that -summary
// names, such as $GITHUB_STEP_SUMMARY. With -annotate, the failures and
// slowdowns are also printed as GitHub's workflow commands, which put them
// on the run's page.
package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

func main() {
	commands := map[string]func([]string) error{"host": host, "tee": tee, "tests": tests, "bench": bench, "changes": changes}
	if len(os.Args) < 2 || commands[os.Args[1]] == nil {
		fmt.Fprintln(os.Stderr, "usage: ci host | tee | tests | bench | changes [flags] [files]")
		os.Exit(2)
	}
	if err := commands[os.Args[1]](os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "ci:", err)
		os.Exit(1)
	}
}

// markdown is where the Markdown goes: the file that -summary names, which
// it adds to, or standard output.
func markdown(summary string) (io.Writer, func() error, error) {
	if summary == "" {
		return os.Stdout, func() error { return nil }, nil
	}
	f, err := os.OpenFile(summary, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return nil, nil, err
	}
	return f, f.Close, nil
}

// annotate prints a GitHub workflow command, such as error or warning, that
// annotates the run with title and message.
func annotate(command, title, message string) {
	escape := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	property := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C")
	fmt.Printf("::%s title=%s::%s\n", command, property.Replace(title), escape.Replace(message))
}
