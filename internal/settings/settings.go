// Package settings reads Roomette's environment variables, all of them here:
// ROOMETTE_ACCEL says what runs the guest's programs, and ROOMETTE_DEBUG
// changes how, to find a fault or to measure. A program that embeds Roomette
// needs neither. The variables of tests are the tests' own.
package settings

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// The values of ROOMETTE_ACCEL.
const (
	AccelAuto = "auto" // a backend where the host has one that can run the guest
	AccelOff  = "off"  // the translators, also where the program selects a backend
	AccelOn   = "on"   // a backend, or Run fails
)

// The values of the setting interpret.
const (
	InterpretAll    = "all"    // all user code
	InterpretX64    = "x64"    // x86-64 code
	InterpretMirror = "mirror" // all, on a copy of the memory, as the browser does
)

// Settings is what the environment asks for.
type Settings struct {
	Accel string // one of the Accel constants

	// ROOMETTE_DEBUG, by its keys.
	Direct    bool   // direct: a backend runs all programs of the host's architecture
	Interpret string // interpret: one of the Interpret constants, or ""
	Stats     int    // stats: 0, 1 or 2 for more
	Strace    string // strace: "", "1" for standard error, or a file
	PerfMap   bool   // perfmap
	CodeCache int    // codecache: MiB, or 0 for the default
	ShareCode bool   // sharecode: the CPUs share translated code
	X64Level  string // x64level: v3, v4 or "" for the host's
	X64Order  string // x64order: tso, scalar, relaxed or turns
	X64Exact  bool   // x64flags=exact
}

func defaults() Settings {
	return Settings{Accel: AccelAuto, ShareCode: true, X64Order: "tso"}
}

// keys are those of ROOMETTE_DEBUG, each with the values that it takes. One
// without a list checks its value itself.
var keys = []struct {
	name   string
	values []string
	set    func(s *Settings, value string) bool
}{
	{"direct", []string{"0", "1"}, func(s *Settings, v string) bool { s.Direct = v == "1"; return true }},
	{"interpret", []string{InterpretAll, InterpretX64, InterpretMirror}, func(s *Settings, v string) bool { s.Interpret = v; return true }},
	{"stats", []string{"0", "1", "2"}, func(s *Settings, v string) bool { s.Stats = int(v[0] - '0'); return true }},
	{"strace", nil, func(s *Settings, v string) bool {
		if s.Strace = v; v == "0" {
			s.Strace = ""
		}
		return v != ""
	}},
	{"perfmap", []string{"0", "1"}, func(s *Settings, v string) bool { s.PerfMap = v == "1"; return true }},
	{"codecache", nil, func(s *Settings, v string) (ok bool) {
		n, err := strconv.Atoi(v)
		s.CodeCache = n
		return err == nil && n >= 1 && n <= 1024
	}},
	{"sharecode", []string{"0", "1"}, func(s *Settings, v string) bool { s.ShareCode = v == "1"; return true }},
	{"x64level", []string{"v3", "v4"}, func(s *Settings, v string) bool { s.X64Level = v; return true }},
	{"x64order", []string{"tso", "scalar", "relaxed", "turns"}, func(s *Settings, v string) bool { s.X64Order = v; return true }},
	{"x64flags", []string{"fast", "exact"}, func(s *Settings, v string) bool { s.X64Exact = v == "exact"; return true }},
}

// Read is what the environment asks for, or the defaults and what is wrong
// with it.
func Read() (Settings, error) {
	return parse(os.Getenv("ROOMETTE_ACCEL"), os.Getenv("ROOMETTE_DEBUG"))
}

// Get is Read for those that cannot fail: roomette.Run reports the error.
func Get() Settings {
	s, _ := Read()
	return s
}

func parse(accel, debug string) (Settings, error) {
	s := defaults()
	switch accel {
	case "":
	case AccelAuto, AccelOff, AccelOn:
		s.Accel = accel
	default:
		return defaults(), fmt.Errorf("ROOMETTE_ACCEL=%s: it is auto, off or on", accel)
	}
next:
	for _, entry := range strings.Split(debug, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, value, _ := strings.Cut(entry, "=")
		var names []string
		for _, k := range keys {
			names = append(names, k.name)
			if k.name != name {
				continue
			}
			if k.values != nil && !slices.Contains(k.values, value) {
				return defaults(), fmt.Errorf("ROOMETTE_DEBUG: %s: %s is %s", entry, name, strings.Join(k.values, ", "))
			}
			if !k.set(&s, value) {
				return defaults(), fmt.Errorf("ROOMETTE_DEBUG: %s: not a value of %s", entry, name)
			}
			continue next
		}
		return defaults(), fmt.Errorf("ROOMETTE_DEBUG: %s: the settings are %s", entry, strings.Join(names, ", "))
	}
	return s, nil
}
