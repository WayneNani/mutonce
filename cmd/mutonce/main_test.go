package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WayneNani/mutonce/internal/run"
)

func TestParseShard(t *testing.T) {
	for s, want := range map[string][2]int{"": {}, "1/1": {1, 1}, "1/4": {1, 4}, "4/4": {4, 4}} {
		if part, parts, err := parseShard(s); err != nil || [2]int{part, parts} != want {
			t.Errorf("%q: %d of %d, %v", s, part, parts, err)
		}
	}
	for _, s := range []string{"0/4", "5/4", "-1/4", "1", "1/", "/4", "1/4/4", "a/b"} {
		if _, _, err := parseShard(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestMCDCGate(t *testing.T) {
	rep := &run.Report{
		MCDCTotal: &run.MCDCSummary{Percent: 97.5},
		MCDCPackages: []run.MCDCSummary{
			{Pkg: "a", Percent: 100},
			{Pkg: "b", Percent: 95},
			{Pkg: "c", Percent: 94.9},
		},
	}
	for _, tc := range []struct {
		min    float64
		perPkg bool
		ok     bool
		msg    string
	}{
		{97.5, false, true, ""},
		{98, false, false, "MC/DC of 97.5 % is below the minimum of 98 %"},
		{94.9, true, true, ""},
		{95, true, false, "MC/DC of 94.9 % in c is below the minimum of 95 %"},
		{100, true, false, "in b is below"},
	} {
		var out strings.Builder
		ok := mcdcGate(&out, rep, tc.min, tc.perPkg)
		if ok != tc.ok || (tc.msg == "") != (out.Len() == 0) || !strings.Contains(out.String(), tc.msg) {
			t.Errorf("min %g, per package %t: %t, %q", tc.min, tc.perPkg, ok, out.String())
		}
	}
	if strings.Count(func() string { var b strings.Builder; mcdcGate(&b, rep, 100, true); return b.String() }(), "\n") != 2 {
		t.Errorf("every package below the minimum must be named")
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}
