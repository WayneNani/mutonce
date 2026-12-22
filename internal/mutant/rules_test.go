package mutant

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/rules.golden")

// Every mutant of testdata/rules.go.txt, with its category, so that a change
// of a rule shows up as a difference. Check the difference by hand before
// accepting it with -update.
func TestRules(t *testing.T) {
	src, err := os.ReadFile("testdata/rules.go.txt")
	if err != nil {
		t.Fatal(err)
	}
	list := func(ops string) (all []Mutant) {
		t.Helper()
		res, err := generateSource(t, ops, string(src))
		if err != nil {
			t.Fatal(err)
		}
		return append(res.Mutants, res.Excluded...)
	}
	byOp := map[Op][]string{}
	var out strings.Builder
	fn := ""
	res, err := generateSource(t, "all", string(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range res.Mutants {
		if m.Func != fn {
			fn = m.Func
			fmt.Fprintf(&out, "%s\n", fn)
		}
		line := fmt.Sprintf("  %d-%d %s: %s  →  %s", m.Line, m.EndLine, m.Op, m.Original, m.Mutated)
		if m.Category != "" {
			line += " [" + m.Category + "]"
		}
		fmt.Fprintln(&out, line)
		byOp[m.Op] = append(byOp[m.Op], line)
	}
	for _, m := range res.Excluded {
		t.Errorf("does not compile: %+v", m)
	}

	golden := filepath.Join("testdata", "rules.golden")
	if *update {
		if err := os.WriteFile(golden, []byte(out.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	got := strings.Split(out.String(), "\n")
	for i := range max(len(want), len(got)) {
		w, g := "", ""
		if i < len(want) {
			w = want[i]
		}
		if i < len(got) {
			g = got[i]
		}
		if w != g {
			t.Fatalf("line %d of the mutants:\n got %s\nwant %s", i+1, g, w)
		}
	}

	// An operator alone gives the same mutants as among the others. Only the
	// bodies with a single statement (Single and _) are left to RET when both
	// are on.
	for _, op := range AllOps {
		ms := list(string(op))
		extra := 0
		for _, m := range ms {
			if m.Op != op {
				t.Errorf("-ops %s: %+v", op, m)
			}
			if op == SBR && (m.Func == "Single" || m.Func == "_") {
				extra++
			}
		}
		if len(ms) != len(byOp[op])+extra || op == SBR && extra != 2 {
			t.Errorf("-ops %s: %d mutants (%d single statements), want %d", op, len(ms), extra, len(byOp[op]))
		}
	}
	if ms := list("none"); len(ms) != 0 {
		t.Errorf("-ops none: %d mutants", len(ms))
	}
}
