package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WayneNani/mutonce/internal/mutant"
)

func undetectedReport(dir string) *Report {
	m := func(line int, op mutant.Op, orig, mutated string) mutant.Mutant {
		return mutant.Mutant{Op: op, Pkg: "example.com/m/p", File: filepath.Join(dir, "p", "a.go"), Line: line, Func: "F", Original: orig, Mutated: mutated}
	}
	return &Report{Dir: dir, Outcomes: []Outcome{
		{Mutant: m(3, mutant.ROR, "a < b", "a <= b"), Status: Survived},
		{Mutant: m(3, mutant.ROR, "a < b", "false"), Status: Killed},
		{Mutant: m(5, mutant.SBR, "if err != nil { …", "statement removed"), Status: Survived},
		{Mutant: m(9, mutant.SBR, "if err != nil { …", "statement removed"), Status: NotCovered},
		{Mutant: m(12, mutant.LCR, "a &&\n\t\tb", "a &&\n\t\tb"), Status: Error},
		{Mutant: m(13, mutant.LCR, "a && b", "a"), Status: Flaky},
	}}
}

func TestBaseline(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "baseline.txt")
	rep := undetectedReport(dir)
	if err := rep.WriteBaseline(file); err != nil {
		t.Fatal(err)
	}
	known, err := ReadBaseline(file)
	if err != nil {
		t.Fatal(err)
	}

	// Moved lines and covered instead of uncovered: nothing new.
	for i := range rep.Outcomes {
		rep.Outcomes[i].Line += 100
	}
	rep.Outcomes[3].Status = Survived
	rep.CompareBaseline(file, known)
	if b := rep.Baseline; b.Known != 4 || len(b.New) != 0 || b.Stale != 0 {
		t.Errorf("unchanged: %+v", b)
	}

	// One killed; one new; a third copy of a mutant known twice.
	rep.Outcomes[0].Status = Killed
	rep.Outcomes[1].Status = Survived
	third := rep.Outcomes[3]
	third.Line = 500
	rep.Outcomes = append(rep.Outcomes, third)
	rep.CompareBaseline(file, known)
	b := rep.Baseline
	if b.Known != 3 || b.Stale != 1 || len(b.New) != 2 || b.New[0].Mutated != "false" || b.New[1].Line != 500 {
		t.Errorf("changed: %+v", b)
	}
	var out strings.Builder
	rep.printBaseline(&out, false)
	for _, want := range []string{"3 undetected mutant(s) known, 2 new", "1 of its entries", "a.go:500  F  SBR"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}

	// In a partial run, missing mutants say nothing about the baseline.
	rep.Diff = "main"
	rep.CompareBaseline(file, known)
	if rep.Baseline.Stale != 0 {
		t.Errorf("diff mode: %d stale entries", rep.Baseline.Stale)
	}
}

func TestReadBaseline(t *testing.T) {
	file := filepath.Join(t.TempDir(), "b.txt")
	if _, err := ReadBaseline(file); err == nil {
		t.Error("missing file accepted")
	}
	for _, tc := range []struct {
		data string
		n    int
		ok   bool
	}{
		{"", 0, true},
		{"# comment\r\n\r\na\tb\tc\td\te\r\n", 1, true},
		{"mode: set\n", 0, false},
	} {
		if err := os.WriteFile(file, []byte(tc.data), 0o644); err != nil {
			t.Fatal(err)
		}
		b, err := ReadBaseline(file)
		if len(b) != tc.n || (err == nil) != tc.ok {
			t.Errorf("%q: %v, %v", tc.data, b, err)
		}
	}
	if err := os.WriteFile(file, []byte("a\tb\tc\td\te\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, _ := ReadBaseline(file); b["a\tb\tc\td\te"] != 1 {
		t.Errorf("line ending kept: %v", b)
	}
}

func TestPrintGitHub(t *testing.T) {
	dir := t.TempDir()
	mod := filepath.Join(dir, "mod")
	writeFiles(t, mod, map[string]string{"p/a.go": "package p\n"})
	t.Setenv("GITHUB_WORKSPACE", dir)
	rep := undetectedReport(mod)
	rep.Outcomes[1].Status = NotCovered
	rep.Outcomes[1].Mutated = "a % b"
	var out strings.Builder
	rep.PrintGitHub(&out)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	want := "::warning file=mod/p/a.go,line=3,title=mutonce%3A no test detects this change::" +
		"ROR survived: a < b  →  a <= b%0AROR not covered: a < b  →  a %25 b"
	if len(lines) != 4 || lines[0] != want {
		t.Errorf("got %d lines, first\n%s\nwant 4, first\n%s", len(lines), lines[0], want)
	}

	rep.CompareBaseline("b", Baseline{baselineKey(rep.Outcomes[0].Mutant): 1})
	out.Reset()
	rep.PrintGitHub(&out)
	if s := out.String(); strings.Contains(s, "a <= b") || !strings.Contains(s, "a %25 b") {
		t.Errorf("with a baseline:\n%s", s)
	}
}
