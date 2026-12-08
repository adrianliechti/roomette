package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/cpu"

	hostcpu "github.com/adrianliechti/roomette/internal/host"
)

// host prints a line of Markdown that names this host: its system, its
// processor and the features of it that change what Roomette's translators
// do, how many CPUs and how much memory it has, and the Go release.
func host([]string) error {
	fmt.Println(hostLine())
	return nil
}

func hostLine() string {
	parts := []string{"**" + runtime.GOOS + "/" + runtime.GOARCH + "**"}
	if model := cpuModel(); model != "" {
		parts = append(parts, model)
	}
	parts = append(parts, fmt.Sprintf("%d CPUs", runtime.NumCPU()))
	if size := memorySize(); size > 0 {
		parts = append(parts, fmt.Sprintf("%.0f GiB", float64(size)/(1<<30)))
	}
	if features := cpuFeatures(); features != "" {
		parts = append(parts, features)
	}
	return strings.Join(append(parts, runtime.Version()), " · ")
}

// cpuFeatures names what decides how guest code runs here: AVX2 and
// AVX-512 on x86-64, which x86-64 guests get as the host's own (x86-64-v4
// only where the host has AVX-512), and on ARM64 the extensions that
// translated code uses as it is, such as LSE for atomics with several CPUs
// and AFP for x86-64 floating point.
func cpuFeatures() string {
	var have []string
	add := func(name string, ok bool) {
		if ok {
			have = append(have, name)
		} else {
			have = append(have, "no "+name)
		}
	}
	switch runtime.GOARCH {
	case "amd64":
		add("AVX2", cpu.X86.HasAVX2)
		add("AVX-512", cpu.X86.HasAVX512F && cpu.X86.HasAVX512BW && cpu.X86.HasAVX512VL && cpu.X86.HasAVX512DQ && cpu.X86.HasAVX512CD)
	case "arm64":
		add("LSE", hostcpu.ARM64.LSE)
		add("FlagM", hostcpu.ARM64.FlagM)
		add("AFP", hostcpu.ARM64.AFP)
		add("SVE", cpu.ARM64.HasSVE)
	}
	return strings.Join(have, ", ")
}

// cpuModel is the processor's name as the system gives it, or "".
func cpuModel() string {
	switch runtime.GOOS {
	case "linux":
		// lscpu names ARM64 cores, which /proc/cpuinfo only numbers.
		if out, err := exec.Command("lscpu").Output(); err == nil {
			if model := field(out, "Model name:"); model != "" && model != "-" {
				return model
			}
		}
		if out, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			return field(out, "model name")
		}
	case "darwin":
		if out, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output(); err == nil {
			return strings.TrimSpace(string(out))
		}
	case "windows":
		out, err := exec.Command("reg", "query", `HKLM\HARDWARE\DESCRIPTION\System\CentralProcessor\0`, "/v", "ProcessorNameString").Output()
		if err == nil {
			if _, model, ok := strings.Cut(string(out), "REG_SZ"); ok {
				return strings.TrimSpace(model)
			}
		}
	}
	return ""
}

// memorySize is the host's physical memory in bytes, or 0.
func memorySize() int64 {
	switch runtime.GOOS {
	case "linux":
		if out, err := os.ReadFile("/proc/meminfo"); err == nil {
			kib, _ := strconv.ParseInt(strings.TrimSuffix(field(out, "MemTotal:"), " kB"), 10, 64)
			return kib << 10
		}
	case "darwin":
		if out, err := exec.Command("sysctl", "-n", "hw.memsize").Output(); err == nil {
			size, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
			return size
		}
	case "windows":
		out, err := exec.Command("powershell", "-NoProfile", "-Command", "(Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory").Output()
		if err == nil {
			size, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
			return size
		}
	}
	return 0
}

// field is the value of the first line of text that begins with name, in
// the "name: value" form of lscpu and /proc.
func field(text []byte, name string) string {
	sc := bufio.NewScanner(bytes.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if rest, ok := strings.CutPrefix(line, name); ok {
			return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), ":"))
		}
	}
	return ""
}
