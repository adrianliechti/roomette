//go:build arm64 || amd64

package host

import (
	"os"
	"path/filepath"
	"testing"
)

// A cgroup runs short when what it has left, with the file pages that it
// may drop, is under a tenth of its limit; one without a limit never.
func TestCgroupShort(t *testing.T) {
	for _, c := range []struct {
		name  string
		files map[string]string
		short bool
	}{
		{"v2 with room", map[string]string{"memory.max": "1000000", "memory.current": "500000", "memory.stat": "anon 1\ninactive_file 0\n"}, false},
		{"v2 full", map[string]string{"memory.max": "1000000", "memory.current": "950000", "memory.stat": "inactive_file 10000\n"}, true},
		{"v2 full of cache", map[string]string{"memory.max": "1000000", "memory.current": "990000", "memory.stat": "inactive_file 400000\n"}, false},
		{"v2 without a limit", map[string]string{"memory.max": "max", "memory.current": "990000"}, false},
		{"v1 full", map[string]string{"memory.limit_in_bytes": "1000000", "memory.usage_in_bytes": "999000", "memory.stat": "cache 1\ntotal_inactive_file 1000\n"}, true},
		{"v1 without a limit", map[string]string{"memory.limit_in_bytes": "9223372036854771712", "memory.usage_in_bytes": "999000"}, false},
	} {
		dir := t.TempDir()
		for name, data := range c.files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := cgroupShort(dir); got != c.short {
			t.Errorf("%s: short %v", c.name, got)
		}
	}
	// This process's own, which a test run should not have filled.
	t.Logf("cgroups %q, short %v", cgroups(), MemoryShort())
}
