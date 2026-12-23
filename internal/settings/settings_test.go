package settings

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	if s, err := parse("", ""); err != nil || s != defaults() {
		t.Errorf("nothing set: %+v, %v", s, err)
	}
	got, err := parse("on", " direct=1,interpret=x64, stats=2,strace=/tmp/a=b,perfmap=1,codecache=64,sharecode=0,x64level=v4,x64order=turns,x64flags=exact,")
	want := Settings{Accel: AccelOn, Direct: true, Interpret: InterpretX64, Stats: 2, Strace: "/tmp/a=b", PerfMap: true,
		CodeCache: 64, X64Level: "v4", X64Order: "turns", X64Exact: true}
	if err != nil || got != want {
		t.Errorf("got %+v, %v\nwant %+v", got, err, want)
	}
	if s, err := parse("auto", "direct=0,stats=0,strace=0,perfmap=0,sharecode=1,x64order=tso,x64flags=fast"); err != nil || s != defaults() {
		t.Errorf("the defaults by name: %+v, %v", s, err)
	}
}

// What is wrong is named, and leaves the defaults.
func TestParseErrors(t *testing.T) {
	for _, c := range []struct{ accel, debug, says string }{
		{"kvm", "", "ROOMETTE_ACCEL=kvm"},
		{"direct", "", "ROOMETTE_ACCEL=direct"},
		{"", "stats", "0, 1, 2"},
		{"", "stats=3", "0, 1, 2"},
		{"", "x64level=v2", "v3, v4"},
		{"", "x64order=weak", "relaxed"},
		{"", "x64flags=1", "fast, exact"},
		{"", "interpret=1", "all, x64, mirror"},
		{"", "codecache=0", "codecache"},
		{"", "codecache=big", "codecache"},
		{"", "strace=", "strace"},
		{"", "stats=1,trace=1", "the settings are direct, interpret"},
	} {
		s, err := parse(c.accel, c.debug)
		if err == nil || !strings.Contains(err.Error(), c.says) || s != defaults() {
			t.Errorf("%q %q: %+v, %v", c.accel, c.debug, s, err)
		}
	}
}
