#!/usr/bin/env python3
"""Run gVisor's checklocks analyzer over the module.

checklocks reads `// +checklocks:mu` above a field (the field is guarded by
mu), `// +checklocks:x.mu` above a function (the caller holds it), and the
other annotations of gvisor.dev/gvisor/tools/checklocks, and reports any
access that does not hold the lock. Go's race detector cannot stand in for
it here: a -race build has the guest's CPUs take turns.

The analyzer is built from the gVisor version that go.mod pins, with the
newest golang.org/x/tools (the pinned one cannot read the standard library
of a newer Go), in a module of its own under a temporary directory, so that
neither becomes a dependency of roomette's.

    python3 tools/checklocks/run.py            # the whole module
    python3 tools/checklocks/run.py ./virtiofs # or some packages
    python3 tools/checklocks/run.py --suggest  # and the fields it guesses
                                               # a lock guards

--suggest adds the analyzer's guesses: fields that it saw accessed with a
lock held each time, and that may want an annotation. They are hints, not
faults, and some are wrong (a field written once before the value is
shared), so they are off unless asked for.
"""

import os
import subprocess
import sys
import tempfile

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

MAIN = """package main

import (
\t"golang.org/x/tools/go/analysis/singlechecker"
\t"gvisor.dev/gvisor/tools/checklocks"
)

func main() { singlechecker.Main(checklocks.Analyzer) }
"""


def go(*args, cwd, env=None):
    """Runs go quietly, and shows what it said if it failed."""
    result = subprocess.run(["go", *args], cwd=cwd, env=env, text=True,
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if result.returncode != 0:
        sys.stderr.write(result.stdout + result.stderr)
        sys.exit(result.returncode)
    return result


def main():
    args = sys.argv[1:]
    suggest = "--suggest" in args
    packages = [a for a in args if a != "--suggest"] or ["./..."]
    gvisor = go("list", "-m", "-f", "{{.Version}}", "gvisor.dev/gvisor", cwd=ROOT).stdout.strip()
    toolchain = go("env", "GOVERSION", cwd=ROOT).stdout.strip()
    env = dict(os.environ, GOTOOLCHAIN=toolchain, GOFLAGS="-mod=mod")
    with tempfile.TemporaryDirectory() as tmp:
        with open(os.path.join(tmp, "main.go"), "w") as f:
            f.write(MAIN)
        go("mod", "init", "checklocks", cwd=tmp, env=env)
        go("get", "gvisor.dev/gvisor@" + gvisor, "golang.org/x/tools@latest", cwd=tmp, env=env)
        go("mod", "tidy", cwd=tmp, env=env)
        tool = os.path.join(tmp, "checklocks")
        go("build", "-o", tool, ".", cwd=tmp, env=env)
        flags = [] if suggest else ["-inferred=false"]
        result = subprocess.run(["go", "vet", "-vettool=" + tool, *flags, *packages], cwd=ROOT)
    sys.exit(result.returncode)


if __name__ == "__main__":
    main()
