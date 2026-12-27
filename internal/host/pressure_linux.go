//go:build arm64 || amd64

package host

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// MemoryShort says whether the host's memory runs short for this process:
// less than a tenth of the system's memory is available (MemAvailable), or
// less than a tenth of a cgroup's limit, of any cgroup that this process is
// in, is unused or file pages that the kernel may drop.
func MemoryShort() bool {
	info := fields("/proc/meminfo", "MemTotal", "MemAvailable")
	if total, available := info["MemTotal"], info["MemAvailable"]; total > 0 && available < total/shortShare {
		return true
	}
	for _, dir := range cgroups() {
		if cgroupShort(dir) {
			return true
		}
	}
	return false
}

// cgroups are the directories of the memory cgroups that this process is
// in, its own and those above it, of cgroup v2 or v1. A cgroup namespace
// shows the process its own cgroup as the root of the mount.
func cgroups() []string {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil
	}
	var dirs []string
	for line := range strings.Lines(string(data)) {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 {
			continue
		}
		var mount string
		switch {
		case parts[0] == "0" && parts[1] == "":
			mount = "/sys/fs/cgroup"
		case strings.Contains(","+parts[1]+",", ",memory,"):
			mount = "/sys/fs/cgroup/memory"
		default:
			continue
		}
		for dir := filepath.Join(mount, parts[2]); ; dir = filepath.Dir(dir) {
			if _, err := os.Stat(dir); err == nil {
				dirs = append(dirs, dir)
			}
			if dir == mount || len(dir) < len(mount) {
				break
			}
		}
	}
	return dirs
}

// cgroupShort says whether a cgroup with a limit has less than a tenth of
// it left, counting the file pages that it may drop as left.
func cgroupShort(dir string) bool {
	limit, used, file := number(dir, "memory.max"), number(dir, "memory.current"), "inactive_file"
	if limit == 0 {
		// cgroup v1, whose limit without one is near 2^63.
		limit, used, file = number(dir, "memory.limit_in_bytes"), number(dir, "memory.usage_in_bytes"), "total_inactive_file"
	}
	if limit == 0 || limit >= 1<<62 || used == 0 {
		return false
	}
	left := limit - min(used, limit) + fields(filepath.Join(dir, "memory.stat"), file)[file]
	return left < limit/shortShare
}

// number is the number in a cgroup's file, or 0 if it has none ("max").
func number(dir, name string) uint64 {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseUint(string(bytes.TrimSpace(data)), 10, 64)
	return n
}

// fields reads the named numbers of a file of lines "name value [kB]", in
// bytes. It is nil if the file cannot be read.
func fields(path string, names ...string) map[string]uint64 {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	values := map[string]uint64{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		name, rest, _ := strings.Cut(s.Text(), " ")
		name = strings.TrimSuffix(name, ":")
		for _, want := range names {
			if name != want {
				continue
			}
			value, unit, _ := strings.Cut(strings.TrimSpace(rest), " ")
			n, _ := strconv.ParseUint(value, 10, 64)
			if unit == "kB" {
				n <<= 10
			}
			values[name] = n
		}
	}
	if s.Err() != nil {
		return nil
	}
	return values
}
