package run

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/WayneNani/mutonce/internal/mutant"
)

// A Baseline counts the undetected mutants known so far, so that a gate only
// fails on new ones. The key of a mutant has no line number, which would
// change with every edit above it; identical mutants of a function are
// counted instead.
type Baseline map[string]int

// BaselineResult compares a run with a baseline.
type BaselineResult struct {
	File  string    `json:"file"`
	Known int       `json:"known"`           // undetected and in the baseline
	Stale int       `json:"stale,omitempty"` // in the baseline, but not undetected any more (full runs only)
	New   []Outcome `json:"new"`
}

const baselineHeader = `# Mutants no test detects, as known to mutonce -baseline.
# Written by mutonce -update-baseline: file, function, operator, original, mutated.
`

func baselineKey(m mutant.Mutant) string {
	fields := []string{path.Join(m.Pkg, filepath.Base(m.File)), m.Func, string(m.Op), m.Original, m.Mutated}
	for i, f := range fields {
		fields[i] = strings.Join(strings.Fields(f), " ") // code may span lines
	}
	return strings.Join(fields, "\t")
}

// ReadBaseline reads a file written by WriteBaseline. An empty file is a
// baseline without known mutants.
func ReadBaseline(file string) (Baseline, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	b := Baseline{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Count(line, "\t") != 4 {
			return nil, fmt.Errorf("%s:%d: not a line of a mutonce baseline", file, i+1)
		}
		b[line]++
	}
	return b, nil
}

// WriteBaseline writes the undetected mutants of a run, sorted, so that
// changes read well in a diff.
func (rep *Report) WriteBaseline(file string) error {
	var keys []string
	for _, o := range rep.undetected() {
		keys = append(keys, baselineKey(o.Mutant)+"\n")
	}
	slices.Sort(keys)
	return os.WriteFile(file, []byte(baselineHeader+strings.Join(keys, "")), 0o644)
}

// CompareBaseline notes which undetected mutants are not in the baseline.
// Among identical mutants of a function, the last ones count as new.
func (rep *Report) CompareBaseline(file string, known Baseline) {
	res := &BaselineResult{File: file, New: []Outcome{}}
	left := map[string]int{}
	for k, n := range known {
		left[k] = n
		res.Stale += n
	}
	for _, o := range rep.undetected() {
		k := baselineKey(o.Mutant)
		if left[k] == 0 {
			res.New = append(res.New, o)
			continue
		}
		left[k]--
		res.Known++
		res.Stale--
	}
	if rep.Diff != "" || rep.Executed < rep.Covered {
		res.Stale = 0 // most mutants did not run
	}
	rep.Baseline = res
}

// undetected lists the mutants that no test detects: survivors and code no
// passing test reaches. The latter belong here, or a gate would pass because
// a test was deleted or fails. So do mutants that could not be run.
func (rep *Report) undetected() []Outcome {
	var out []Outcome
	for _, o := range rep.Outcomes {
		if o.Status == Survived || o.Status == NotCovered || o.Status == Error {
			out = append(out, o)
		}
	}
	return out
}

func (rep *Report) printBaseline(w io.Writer, verbose bool) {
	b := rep.Baseline
	if b == nil {
		return
	}
	fmt.Fprintf(w, "\nBaseline %s: %d undetected mutant(s) known, %d new\n", b.File, b.Known, len(b.New))
	if b.Stale > 0 {
		fmt.Fprintf(w, "  %d of its entries did not come up in this run; -update-baseline removes them.\n", b.Stale)
	}
	shown := b.New
	if !verbose && len(shown) > detailLimit {
		shown = shown[:detailLimit]
	}
	for _, o := range shown {
		fmt.Fprintf(w, "  %s:%d  %s  %s  %s  %s\n", rep.rel(o.File), o.Line, funcLabel(o), o.Op, change(o), o.Status)
	}
	if len(shown) < len(b.New) {
		fmt.Fprintf(w, "  … and %d more (-v shows all, -json saves them)\n", len(b.New)-len(shown))
	}
}
