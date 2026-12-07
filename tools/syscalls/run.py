#!/usr/bin/env python3
"""Run gVisor's system call tests in a Roomette guest.

gVisor's tests (test/syscalls in github.com/google/gvisor) are some 260
programs of googletest cases, each for a part of Linux's system call
interface, written against Linux's own behaviour: what a guest's programs
see of Roomette, its kernel and its translation of their code. This builds
them and runs them in a guest:

1. It fetches gVisor's tests at GVISOR_REV, or takes a checkout (--gvisor).
2. It reads the Bazel BUILD files of test/syscalls and test/util with
   Python's ast, as the Starlark that they are, and writes a ninja file
   that builds each test as a static program for the guest's architecture.
3. It builds them in Docker, with the compiler and the libraries (abseil,
   googletest, benchmark) of this directory's Dockerfile.
4. It boots guests with guest/main.go: the programs are in a share that the
   guest reads, and each writes googletest's results into one that it
   writes. Each test runs in namespaces of its own, as gVisor's runner
   has it, and each case on its own where gVisor's runner gives it a
   sandbox. A test that hangs is stopped after its time, and a guest that
   stops is booted again for the tests after it.
5. It says what passed and what failed, case by case, and exits with 1 if
   anything failed that skip.txt does not expect.

    python3 tools/syscalls/run.py                  # all, for arm64 guests
    python3 tools/syscalls/run.py --arch x86_64    # for x86-64 guests
    python3 tools/syscalls/run.py 'pipe*' open_test --jobs 4

skip.txt lists the tests and cases that are not run, and why. A failing
case that is expected (a feature that the kernel does not have) goes there;
--skips prints the lines for every case that failed.

The work (the checkout, the build and the results) is under --work, by
default roomette-syscalls in the system's temporary directory, and a second
run reuses it: ninja builds again only what changed.
"""

import argparse
import ast
import collections
import fnmatch
import hashlib
import json
import os
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import threading
import time

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))

# gVisor's tests at a commit of its master branch. The Dockerfile builds
# the libraries at the versions that this commit's MODULE.bazel names.
GVISOR_URL = "https://github.com/google/gvisor.git"
GVISOR_REV = "38cbf95d9f41ea8126699f23f46fe0569302b379"

# The packages whose BUILD files the tests need, and where the list of
# tests is.
PACKAGES = ["test/util", "test/syscalls/linux", "test/syscalls/linux/rseq"]
TESTS_BUILD = "test/syscalls/BUILD"

# Bazel's timeout for a test of each size, in seconds; a test runs for that
# long times --slowdown before it is stopped.
SIZES = {"small": 60, "medium": 300, "large": 900, "enormous": 3600}
TIMEOUTS = {"short": 60, "moderate": 300, "long": 900, "eternal": 3600}

# The ephemeral ports of a test that gVisor's runner limits them for
# (limit_ephemeral_ports), as its setup_container does.
PORTS = "32768 32818"

# In the guest: where the programs are, and where they write.
GUEST_TESTS = "/tests"
GUEST_OUT = "/out"


# -- Reading BUILD files ------------------------------------------------------

class Rule:
    """A cc_binary or cc_library of a BUILD file."""

    def __init__(self, kind, pkg, args):
        self.kind = kind
        self.pkg = pkg
        self.name = args["name"]
        self.srcs = args.get("srcs", [])
        self.deps = list(args.get("deps", []))
        if "malloc" in args:
            self.deps.append(args["malloc"])
        self.data = args.get("data", [])
        self.copts = args.get("copts", [])
        self.linkopts = args.get("linkopts", [])
        self.defines = args.get("defines", [])
        self.alwayslink = bool(args.get("alwayslink"))

    @property
    def label(self):
        return f"//{self.pkg}:{self.name}"


class BuildFile:
    """Evaluates a BUILD file's calls, as much of Starlark as gVisor's test
    BUILD files use: lists, strings, + and the macros of tools/defs.bzl,
    whose values outside Google are known."""

    def __init__(self, arch):
        self.arch = arch

    def value(self, node):
        if isinstance(node, ast.Constant):
            return node.value
        if isinstance(node, ast.List):
            return [self.value(e) for e in node.elts]
        if isinstance(node, ast.Dict):
            return {self.value(k): self.value(v) for k, v in zip(node.keys, node.values)}
        if isinstance(node, ast.BinOp) and isinstance(node.op, ast.Add):
            return self.value(node.left) + self.value(node.right)
        if isinstance(node, ast.Name):
            # The googletest and benchmark libraries, which every test links.
            if node.id in ("gtest", "gbenchmark", "gbenchmark_internal"):
                return "@external"
            raise ValueError(f"unknown name {node.id}")
        if isinstance(node, ast.Call) and isinstance(node.func, ast.Name):
            kw = {k.arg: self.value(k.value) for k in node.keywords}
            f = node.func.id
            if f == "select_gtest":
                return ["@external"]
            if f == "select_system":
                return kw.get("linux", ["__linux__"])
            if f == "select_arch":
                key = {"x86_64": "amd64", "aarch64": "arm64"}[self.arch]
                choice = kw.get(key)
                return kw.get("default", []) if choice is None else choice
            if f in ("coreutil", "default_net_util"):
                return []
            raise ValueError(f"unknown call {f}()")
        raise ValueError(f"unknown expression {ast.dump(node)}")

    def calls(self, path):
        """Yields each top-level call of the file as its name and its keyword
        arguments, evaluated. Arguments that cannot be are left out: what
        Bazel alone uses (visibility, licenses, toolchains)."""
        tree = ast.parse(open(path).read(), path)
        for stmt in tree.body:
            if not (isinstance(stmt, ast.Expr) and isinstance(stmt.value, ast.Call)):
                continue
            call = stmt.value
            if not isinstance(call.func, ast.Name) or call.func.id == "load":
                continue
            args = {}
            for k in call.keywords:
                try:
                    args[k.arg] = self.value(k.value)
                except ValueError:
                    pass
            yield call.func.id, args


def label(ref, pkg):
    """The package and name that a label names, from a rule in pkg."""
    if ref.startswith(":"):
        return pkg, ref[1:]
    if ref.startswith("//"):
        path, _, name = ref[2:].partition(":")
        return path, name or path.rsplit("/", 1)[-1]
    return pkg, ref


class Tree:
    """The rules of gVisor's test packages, for an architecture."""

    def __init__(self, src, arch):
        self.src = src
        self.rules = {}
        reader = BuildFile(arch)
        for pkg in PACKAGES:
            for kind, args in reader.calls(os.path.join(src, pkg, "BUILD")):
                if kind in ("cc_binary", "cc_library", "cc_test", "sh_binary"):
                    r = Rule(kind, pkg, args)
                    self.rules[r.label] = r
        # (name, seconds, each, ports): each is for a test whose cases
        # gVisor's runner runs in a sandbox each (one_sandbox = False), and
        # one that limits the ephemeral ports (and that gVisor shards, so
        # that its cases do not run out of them); ports for one that limits
        # them.
        self.tests = []
        for kind, args in reader.calls(os.path.join(src, TESTS_BUILD)):
            if kind == "syscall_test":
                pkg, name = label(args["test"], "test/syscalls")
                seconds = TIMEOUTS.get(args.get("timeout"), SIZES[args.get("size", "small")])
                ports = bool(args.get("limit_ephemeral_ports", False))
                each = not args.get("one_sandbox", True) or ports
                self.tests.append((name, seconds, each, ports))

    def rule(self, ref, pkg):
        p, n = label(ref, pkg)
        return self.rules.get(f"//{p}:{n}")

    def closure(self, rule):
        """The libraries that a rule needs, its own deps first."""
        seen, order = set(), []

        def visit(r):
            for d in r.deps:
                if d.startswith("@"):
                    continue
                lib = self.rule(d, r.pkg)
                if lib is None:
                    raise KeyError(f"{r.label}: no rule {d}")
                if lib.label not in seen:
                    seen.add(lib.label)
                    order.append(lib)
                    visit(lib)

        visit(rule)
        return order


# -- Writing the ninja file ---------------------------------------------------

def ninja_file(tree, arch, tests, out):
    """Writes the ninja file that builds the tests and the programs that
    they run, at their path in gVisor's tree under root/. Paths are the
    container's: /src is gVisor's checkout, /roomette this directory, and
    /work the work directory. It returns the programs that it builds."""
    lines = [
        f"cxx = {arch}-linux-gnu-g++",
        f"ar = {arch}-linux-gnu-ar",
        # Ubuntu's compiler fortifies calls by default, and some tests make
        # calls that it rejects on purpose, as an openat with O_TMPFILE and no
        # mode.
        "cflags = -std=c++17 -O2 -g0 -pthread -I/src -isystem /deps/include -U_FORTIFY_SOURCE "
        "-Wno-deprecated-declarations -Wno-unused-result -Wno-error",
        "rule cxx",
        "  command = $cxx -MMD -MF $out.d $cflags $defines $copts -c $in -o $out",
        "  depfile = $out.d",
        "  deps = gcc",
        "  description = CXX $in",
        # A library is an archive, from which a program takes what it needs,
        # as with Bazel: a test with a main() of its own then does not take
        # test_main's. One that is to be linked whole (alwayslink) is linked
        # as its objects.
        "rule ar",
        "  command = rm -f $out && $ar rcs $out $in",
        "  description = AR $out",
        # The libraries and googletest's, benchmark's and abseil's archives
        # are in a group: abseil's need each other in no fixed order.
        "rule link",
        "  command = $cxx -static -pthread -s -o $out $in "
        "-Wl,--start-group $archives /deps/lib/*.a -Wl,--end-group $linkopts -lrt",
        "  description = LINK $out",
        # The rseq test's program has no C library: it makes the system calls
        # itself, as the genrule of test/syscalls/linux/rseq does.
        "rule rseq",
        "  command = $cxx -I/src -Wall -O2 -std=c++17 -static -nostdlib "
        "-ffreestanding -fno-exceptions -no-pie -o $out $in",
        "  description = RSEQ $out",
        "rule copy",
        "  command = cp $in $out && chmod +x $out",
    ]
    objects = {}

    def compile(rule):
        if rule.label in objects:
            return objects[rule.label]
        defines = set(rule.defines)
        for lib in tree.closure(rule):
            defines.update(lib.defines)
        objs = []
        for s in rule.srcs:
            if s.startswith("//") or s.startswith(":"):
                p, n = label(s, rule.pkg)
                path = f"{p}/{n}"
            else:
                path = f"{rule.pkg}/{s}"
            if not path.endswith((".cc", ".c")):
                continue
            src = f"/src/{path}"
            if path == "test/util/test_util_runfiles.cc":
                src = "/roomette/runfiles.cc"
            obj = f"/work/obj-{arch}/{rule.pkg}/{rule.name}/{os.path.basename(path)}.o"
            lines.append(f"build {obj}: cxx {src}")
            if defines:
                lines.append("  defines = " + " ".join("-D" + shlex.quote(d) for d in sorted(defines)))
            if rule.copts:
                lines.append("  copts = " + " ".join(shlex.quote(c) for c in rule.copts))
            objs.append(obj)
        objects[rule.label] = objs
        return objs

    archives = {}

    def archive(rule):
        """The archive of a library, or None for one without sources."""
        if rule.label not in archives:
            objs = compile(rule)
            archives[rule.label] = None
            if objs:
                path = f"/work/obj-{arch}/{rule.pkg}/{rule.name}/lib.a"
                lines.append(f"build {path}: ar " + " ".join(objs))
                archives[rule.label] = path
        return archives[rule.label]

    built = {}

    def program(rule):
        if rule.label in built:
            return built[rule.label]
        out_path = f"/work/root-{arch}/{rule.pkg}/{rule.name}"
        built[rule.label] = out_path
        objs, libs = compile(rule), []
        linkopts = list(rule.linkopts)
        for lib in tree.closure(rule):
            if lib.alwayslink:
                objs = objs + compile(lib)
            elif archive(lib):
                libs.append(archives[lib.label])
            linkopts += lib.linkopts
        lines.append(f"build {out_path}: link " + " ".join(objs) + (" | " + " ".join(libs) if libs else ""))
        if libs:
            lines.append("  archives = " + " ".join(libs))
        if linkopts:
            lines.append("  linkopts = " + " ".join(shlex.quote(o) for o in linkopts))
        for d in rule.data:
            p, n = label(d, rule.pkg)
            data = tree.rules.get(f"//{p}:{n}")
            if data is not None and data.kind == "cc_binary":
                program(data)
            elif data is not None and data.kind == "sh_binary":
                script_out = f"/work/root-{arch}/{p}/{n}"
                if data.label not in built:
                    built[data.label] = script_out
                    lines.append(f"build {script_out}: copy /src/{p}/{data.srcs[0]}")
            elif (p, n) == ("test/syscalls/linux/rseq", "rseq"):
                arch_name = {"x86_64": "amd64", "aarch64": "arm64"}[arch]
                srcs = [f"critical_{arch_name}.S", f"start_{arch_name}.S", "rseq.cc"]
                rseq_out = f"/work/root-{arch}/{p}/{n}"
                if rseq_out not in built.values():
                    built[f"//{p}:{n}"] = rseq_out
                    lines.append(f"build {rseq_out}: rseq " + " ".join(f"/src/{p}/{s}" for s in srcs))
            else:
                print(f"note: {rule.name} runs {d}, which is not built here", file=sys.stderr)
        return out_path

    for name, *_ in tests:
        r = tree.rules.get(f"//test/syscalls/linux:{name}")
        if r is None:
            print(f"note: no rule for {name}", file=sys.stderr)
            continue
        program(r)
    os.makedirs(os.path.dirname(out), exist_ok=True)
    with open(out, "w") as f:
        f.write("\n".join(lines) + "\n")
    return built


# -- Building -----------------------------------------------------------------

def run(cmd, **kw):
    print("+", " ".join(shlex.quote(c) for c in cmd), file=sys.stderr)
    return subprocess.run(cmd, **kw)


def fetch(work):
    """A checkout of gVisor's test sources at GVISOR_REV."""
    dest = os.path.join(work, "gvisor-" + GVISOR_REV[:12])
    if os.path.exists(os.path.join(dest, TESTS_BUILD)):
        return dest
    os.makedirs(dest, exist_ok=True)
    git = ["git", "-C", dest]
    for cmd in (git + ["init", "-q"],
                git + ["remote", "add", "origin", GVISOR_URL],
                git + ["fetch", "-q", "--depth=1", "--filter=blob:none", "origin", GVISOR_REV],
                git + ["sparse-checkout", "set", "test/util", "test/syscalls"],
                git + ["checkout", "-q", "--detach", "FETCH_HEAD"]):
        if run(cmd).returncode != 0:
            sys.exit("cannot fetch gVisor's tests")
    return dest


def image(arch):
    """Builds the image with the compiler and the libraries, named for the
    Dockerfile's contents."""
    digest = hashlib.sha256(open(os.path.join(HERE, "Dockerfile"), "rb").read()).hexdigest()[:12]
    name = f"roomette-syscalls:{arch}-{digest}"
    if run(["docker", "image", "inspect", name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode != 0:
        if run(["docker", "build", "--build-arg", f"ARCH={arch}", "-t", name, HERE]).returncode != 0:
            sys.exit("cannot build the image")
    return name


def build(args, src, tree, tests):
    built = ninja_file(tree, args.arch, tests, os.path.join(args.work, f"build-{args.arch}", "build.ninja"))
    name = args.image or image(args.arch)
    user = [] if os.name != "posix" else ["-u", f"{os.getuid()}:{os.getgid()}"]
    log = os.path.join(args.work, f"build-{args.arch}", "build.log")
    with open(log, "w") as f:
        result = run(["docker", "run", "--rm", *user, "-v", f"{src}:/src:ro", "-v", f"{HERE}:/roomette:ro",
                      "-v", f"{args.work}:/work", name,
                      "ninja", "-k", "0", "-j", str(os.cpu_count() or 4), "-C", f"/work/build-{args.arch}"],
                     stdout=f, stderr=subprocess.STDOUT)
    if result.returncode != 0:
        failed = sorted(set(re.findall(r"^FAILED: (?:\S+ )*?/work/(?:root|obj)-\w+/test/syscalls/linux/([\w-]+)",
                                       open(log).read(), re.M)))
        print(f"the build failed for some programs (see {log}): {', '.join(failed) or '?'}", file=sys.stderr)
    return {k: v.replace("/work", args.work, 1) for k, v in built.items()}


# -- Running ------------------------------------------------------------------

def skips(path, arch):
    """skip.txt: a test to leave out, or a test and a googletest pattern of
    cases (name:Suite.Case), a line each, with # and why. [x86_64] or
    [aarch64] at the start of a line is for that architecture only."""
    whole, cases = set(), collections.defaultdict(list)
    for line in open(path):
        line = line.split("#", 1)[0].strip()
        if not line:
            continue
        m = re.match(r"\[(\w+)\]\s*(.*)", line)
        if m:
            if m.group(1) != arch:
                continue
            line = m.group(2)
        name, _, pattern = line.partition(":")
        if pattern:
            cases[name].append(pattern)
        else:
            whole.add(name)
    return whole, cases


SCRIPT = """#!/bin/busybox sh
B=/bin/busybox
# A session for the script, which init is not in: the tests are in it and
# in its process group, as under gVisor's runner, and lead neither, so
# that they can make their own.
[ -n "$SESSION" ] || SESSION=1 exec $B setsid $B sh "$0"
$B mkdir -p /proc /sys /dev /tmp {tests} {out}
$B mount -t proc proc /proc
$B mount -t sysfs sysfs /sys
$B mount -t devtmpfs devtmpfs /dev 2>/dev/null
$B mkdir -p /dev/shm /dev/pts
$B mount -t tmpfs tmpfs /dev/shm
$B mount -t devpts devpts /dev/pts
$B mount -t tmpfs tmpfs /tmp
$B mount -t virtiofs tests {tests} || exec $B poweroff -f
$B mount -t virtiofs out {out} || exec $B poweroff -f
# What the tests take a system to have: the usual directories at the top,
# /dev/fd, and a bash for their scripts, which BusyBox's shell stands in
# for.
$B mkdir -p /etc /lib /usr /sbin
[ -e /dev/fd ] || $B ln -s /proc/self/fd /dev/fd
# What udev makes of a device node that every user may open.
[ -e /dev/net/tun ] && $B chmod 666 /dev/net/tun
[ -e /bin/bash ] || printf '#!/bin/busybox sh\\nexec /bin/busybox sh "$@"\\n' > /bin/bash
$B chmod 755 /bin/bash
# As many open files as a container gets, which some tests need.
ulimit -n 1048576
export PATH=/bin:/sbin HOME=/tmp TEST_SRCDIR={tests}
# What gVisor's runner tells a test that runs on Linux itself: that the
# machine has every feature that a test may ask about, but two that the
# guest's x86-64 has not, as gVisor's platforms without them say: 32-bit
# code (no far call or jump to a 32-bit segment, nor i386's system calls)
# and the alignment check of EFLAGS.AC.
export GVISOR_PLATFORM_SUPPORT=32BIT:FALSE,ALIGNMENT_CHECK:FALSE,INT3:TRUE,MULTIPROCESS:TRUE,VSYSCALL:TRUE
# The guest is here within milliseconds of its boot, and Linux takes the
# time of a connection's last TCP timestamp, in seconds since then, of 0
# for none: a port that a connection closed in the first second is not
# reused while it waits (TIME-WAIT), as the stress tests take it to be.
$B sleep 1
one() {{
  # $1 the test, $2 its cases, $3 its time, $4 where its results go, $5
  # its ephemeral ports if it limits them. It has namespaces of its own,
  # as with gVisor's runner: what it changes of the network (its sysctls
  # among it), the host's name or the mounts, the tests after it do not
  # see.
  $B mkdir -p /tmp/t
  (cd /tmp/t && TEST_TMPDIR=/tmp/t $B unshare -m -n -u -i -- $B sh -c '
      $0 ip link set lo up || exit 125
      [ -z "$1" ] || echo "$1" > /proc/sys/net/ipv4/ip_local_port_range || exit 125
      shift; exec $0 timeout "$@"' \\
      $B "$5" "$3" {tests}/test/syscalls/linux/"$1" --gtest_filter="$2" --gtest_output=json:"$4" >> {out}/"$1".log 2>&1)
  r=$?
  $B rm -rf /tmp/t
  return $r
}}
run() {{
  # $1 the test, $2 its cases, $3 its time, $4 1 to run each case on its
  # own, $5 its ephemeral ports if it limits them.
  echo "@@start $1"
  : > {out}/"$1".log
  rc=0
  if [ "$4" = 1 ]; then
    $B mkdir -p {out}/"$1".cases
    n=0
    for c in $({tests}/test/syscalls/linux/"$1" --gtest_filter="$2" --gtest_list_tests 2>/dev/null |
        $B awk '/^[^ ]/ {{ s = $1 }} /^  / {{ print s $1 }}'); do
      n=$((n + 1))
      echo "@@case $1 $c"
      one "$1" "$c" "$3" {out}/"$1".cases/$n.json "$5" || rc=$?
    done
    # A program with no cases for this architecture says so itself.
    [ $n -gt 0 ] || one "$1" "$2" "$3" {out}/"$1".json "$5" || rc=$?
  else
    one "$1" "$2" "$3" {out}/"$1".json "$5" || rc=$?
  fi
  echo "@@done $1 $rc"
}}
{runs}
$B sync
exec $B poweroff -f
"""


def script(batch):
    runs = "\n".join(f"run {shlex.quote(n)} {shlex.quote(f)} {t} {int(each)} {shlex.quote(PORTS if ports else '')}"
                     for n, f, t, each, ports in batch)
    return SCRIPT.format(tests=GUEST_TESTS, out=GUEST_OUT, runs=runs)


class Guests:
    """Runs the tests in guests, --jobs at once, each guest a batch of
    tests one after the other."""

    def __init__(self, args, driver, root, out):
        self.args, self.driver, self.root, self.out = args, driver, root, out
        self.codes = {}
        self.lock = threading.Lock()
        self.boots = 0

    def guest(self, batch):
        """Runs a batch in one guest, and boots another for what is left
        if the guest stops in a test."""
        while batch:
            with self.lock:
                self.boots += 1
                n = self.boots
            path = os.path.join(self.out, f"guest-{n}.sh")
            with open(path, "w") as f:
                f.write(script(batch))
            console = open(os.path.join(self.out, f"console-{n}.log"), "w")
            quiet = max(b[2] for b in batch) + 120
            cmd = [self.driver, "-tests", self.root, "-out", self.out, "-script", path,
                   "-cpus", str(self.args.cpus), "-quiet", f"{quiet}s"]
            if self.args.kernel:
                cmd += ["-kernel", self.args.kernel]
            p = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, errors="replace")
            current, done = None, set()
            for line in p.stdout:
                console.write(line)
                m = re.match(r"@@(start|done) (\S+)(?: (\d+))?", line.strip())
                if not m:
                    continue
                if m.group(1) == "start":
                    current = m.group(2)
                else:
                    done.add(m.group(2))
                    current = None
                    with self.lock:
                        self.codes[m.group(2)] = int(m.group(3))
                    self.progress(m.group(2), int(m.group(3)))
            code = p.wait()
            console.close()
            left = [b for b in batch if b[0] not in done]
            if current is not None:
                with self.lock:
                    self.codes[current] = f"guest stopped ({code})"
                self.progress(current, None)
                left = [b for b in left if b[0] != current]
            elif left and not done:
                print(f"a guest stopped before its first test ({code}): see {console.name}", file=sys.stderr)
                for name, *_ in left:
                    with self.lock:
                        self.codes[name] = f"guest stopped ({code})"
                return
            batch = left

    def progress(self, name, code):
        with self.lock:
            n = len(self.codes)
        state = "ok" if code == 0 else f"exit {code}" if code is not None else "guest stopped"
        print(f"[{n}/{self.total}] {name}: {state}", file=sys.stderr, flush=True)

    def run(self, work):
        self.total = len(work)
        jobs = max(1, min(self.args.jobs, len(work)))
        batches = [work[i::jobs] for i in range(jobs)]
        threads = [threading.Thread(target=self.guest, args=(b,)) for b in batches]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        return self.codes


def cases(out, name):
    """The cases of a test's googletest JSON (or JSONs, one a case, for a
    test whose cases run on their own): name, and passed, failed or
    skipped. None if the test wrote none (it crashed or was stopped)."""
    paths = [os.path.join(out, name + ".json")]
    each = os.path.join(out, name + ".cases")
    if os.path.isdir(each) and os.listdir(each):
        paths = [os.path.join(each, f) for f in sorted(os.listdir(each))]
    result = None
    for path in paths:
        try:
            doc = json.load(open(path))
        except (OSError, ValueError):
            continue
        result = result or []
        for suite in doc.get("testsuites", []):
            for case in suite.get("testsuite", []):
                full = f"{suite['name']}.{case['name']}"
                if case.get("status") == "NOTRUN" or case.get("result") in ("SKIPPED", "SUPPRESSED"):
                    result.append((full, "skipped"))
                elif case.get("failures"):
                    result.append((full, "failed"))
                else:
                    result.append((full, "passed"))
    return result


def unfinished(out, name):
    """The cases that a test's log started and did not finish: the one it
    stopped in, or, for a test whose cases run on their own, each that
    crashed."""
    path = os.path.join(out, name + ".log")
    if not os.path.exists(path):
        return []
    started, result = None, []
    for line in open(path, errors="replace"):
        # googletest's lines can follow a test's own output on a line,
        # which it ended without a newline.
        m = re.search(r"\[ RUN      \] (\S+)", line)
        if m:
            if started:
                result.append(started)
            started = m.group(1)
        elif re.search(r"\[ +(OK|FAILED|SKIPPED) +\] ", line):
            started = None
    return result + [started] if started else result


def main():
    p = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    p.add_argument("tests", nargs="*", help="patterns of tests to run (all if none)")
    p.add_argument("--arch", choices=["aarch64", "x86_64"], default="aarch64",
                   help="the architecture of the guest's programs")
    p.add_argument("--gvisor", help="a checkout of gVisor to take the tests from")
    p.add_argument("--work", default=os.path.join(tempfile.gettempdir(), "roomette-syscalls"))
    p.add_argument("--image", help="a Docker image of the Dockerfile to build with, instead of building it")
    p.add_argument("--jobs", type=int, default=1, help="how many guests run tests at once")
    p.add_argument("--cpus", type=int, default=2, help="how many CPUs each guest has")
    p.add_argument("--slowdown", type=float, default=4, help="how many times its Bazel timeout a test may run")
    p.add_argument("--kernel", help="a kernel bundle to boot instead of the embedded one")
    p.add_argument("--skip", default=os.path.join(HERE, "skip.txt"))
    p.add_argument("--skips", action="store_true", help="print skip.txt lines for every case that failed")
    p.add_argument("--build-only", action="store_true")
    args = p.parse_args()
    args.work = os.path.abspath(args.work)
    os.makedirs(args.work, exist_ok=True)

    src = os.path.abspath(args.gvisor) if args.gvisor else fetch(args.work)
    tree = Tree(src, args.arch)
    whole, skipped_cases = skips(args.skip, args.arch)
    tests = [t for t in tree.tests
             if (not args.tests or any(fnmatch.fnmatch(t[0], pat) for pat in args.tests)) and t[0] not in whole]
    if not tests:
        sys.exit("no tests to run")
    built = build(args, src, tree, tests)
    if args.build_only:
        return

    driver = os.path.join(args.work, "driver")
    if run(["go", "build", "-o", driver, "./tools/syscalls/guest"], cwd=ROOT).returncode != 0:
        sys.exit("cannot build the driver")
    out = os.path.join(args.work, f"results-{args.arch}")
    os.makedirs(out, exist_ok=True)
    for f in os.listdir(out):
        path = os.path.join(out, f)
        shutil.rmtree(path) if os.path.isdir(path) else os.remove(path)

    work, missing = [], []
    for name, seconds, each, ports in tests:
        if not os.path.exists(built.get(f"//test/syscalls/linux:{name}", "")):
            missing.append(name)
            continue
        negative = ":".join(skipped_cases.get(name, []))
        work.append((name, "*" + ("-" + negative if negative else ""), int(seconds * args.slowdown), each, ports))
    root = os.path.join(args.work, f"root-{args.arch}")
    started = time.time()
    codes = Guests(args, driver, root, out).run(work)

    totals = collections.Counter()
    failures, lines = [], []
    for name, *_ in work:
        code = codes.get(name, "not run")
        got = cases(out, name)
        stopped = unfinished(out, name)
        if got is not None:
            for _, state in got:
                totals[state] += 1
            totals["failed"] += len(stopped)
            bad = [c for c, s in got if s == "failed"] + stopped
            failures += [(name, c) for c in bad]
            if bad or code != 0:
                lines.append(f"FAIL {name}: " + (f"{len(bad)} of {len(got) + len(stopped)} cases failed: " +
                                                ", ".join(bad) if bad else f"exit {code}"))
        else:
            why = "stopped after its time" if code == 143 else \
                f"exit {code}" if isinstance(code, int) else code
            lines.append(f"FAIL {name}: {why}" + (f" in {stopped[-1]}" if stopped else ""))
            totals["programs that ended without results"] += 1
            failures += [(name, c) for c in stopped]
    for name in missing:
        lines.append(f"FAIL {name}: not built")
    summary = os.path.join(out, "summary.txt")
    with open(summary, "w") as f:
        f.write("\n".join(lines) + "\n")
    print("\n".join(lines))
    print(f"{len(work)} tests in {time.time() - started:.0f} s: " +
          ", ".join(f"{v} {k}" for k, v in sorted(totals.items())) +
          f"; {len(missing)} not built. Results: {out}")
    if args.skips and failures:
        print("\n# skip.txt lines for the cases that failed:")
        for name, case in failures:
            print(f"{name}:{case}  # ")
    sys.exit(1 if lines else 0)


if __name__ == "__main__":
    main()
