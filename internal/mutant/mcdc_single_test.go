package mutant

import (
	"go/parser"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const singleA = `package a

type B bool

func Get() B { return true }
`

const singleC = `package c

import "example.com/m/a"

func Get() a.B { return a.Get() }
`

const singleSrc = `package m

import (
	"fmt"

	"example.com/m/c"
)

type Flag bool

const debug = false

func Basic(err error, n int, ok bool) bool {
	if err != nil {
		return false
	}
	for i := 0; i < n; i++ {
	}
	if debug {
		return true
	}
	x := !ok
	y := (n == 2)
	return !!ok && x || y
}

func Done(done chan bool) bool {
	if <-done {
		return true
	}
	return false
}

func Less(a, b int) Flag { return a < b }
func Flip(f Flag) Flag   { return !f }

// Foreign has a named bool type that this file cannot spell.
func Foreign() bool { return bool(!c.Get()) }

func Day(n int) string {
	switch n {
	case 0, 6:
		return "weekend"
	}
	switch m := n; m {
	case 1:
		return "monday"
	case 2:
		return "tuesday"
	}
	switch 1 {
	case 1:
	}
	switch {
	case n > 3:
		return "late"
	}
	return ""
}

func Kind(v any) string {
	switch v.(type) {
	case nil:
		return "nil"
	case int,
		int64:
		return "int"
	}
	switch x := v.(type) {
	case nil, error:
		return fmt.Sprint(x)
	case fmt.Stringer:
		return x.String()
	}
	return ""
}

func Recovered() (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ok = true
		}
	}()
	panic(1)
}
`

// writeFiles creates files below dir, with their directories.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func writeSingleModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":    "module example.com/m\n\ngo 1.24\n",
		"m.go":      singleSrc,
		"a/a.go":    singleA,
		"c/c.go":    singleC,
		"m_test.go": "package m\n",
	})
	return dir
}

func TestGenerateSingleConditions(t *testing.T) {
	dir := writeSingleModule(t)
	res, err := Generate(dir, []string{"."}, Options{Ops: map[Op]bool{}, MCDC: true}, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range res.Decisions {
		got = append(got, d.Expr)
		if len(d.Conds) != 1 && d.Expr != "!!ok && x || y" {
			t.Errorf("%s: %d conditions", d.Expr, len(d.Conds))
		}
	}
	want := []string{
		"err != nil", "i < n", "!ok", "n == 2", "!!ok && x || y", "<-done",
		"a < b", "!f",
		"n == 0", "n == 6", "m == 1", "m == 2", "n > 3",
		"v.(type) == nil", "v.(type) == int", "v.(type) == int64",
		"v.(type) == nil", "v.(type) == error", "v.(type) == fmt.Stringer",
		"r != nil",
	}
	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Errorf("decisions\n got %q\nwant %q", got, want)
	}
	if len(res.SkippedDecisions) != 1 || res.SkippedDecisions[0].Expr != "!c.Get()" || res.SkippedDecisions[0].Reason != SkipNamedBool {
		t.Errorf("skipped: %+v", res.SkippedDecisions)
	}
	src := overlayOf(res, "m.go")
	for _, frag := range []string{
		"x := !_moB(3, 1, ok)",
		"y := (_moB(4, 0, n == 2))",
		"(!!_moC(&_mov, 0, ok) && _moC(&_mov, 1, x) || _moC(&_mov, 2, y))",
		"if _moB(6, 0, <-done) {",
		"Flag(_moB(7, 0, bool(a < b)))",
		"Flag(!_moB(8, 1, bool(f)))",
		"switch _mot := n; {",
		"case _moB(10, 0, _mot == (0)), _moB(11, 0, _mot == (6)):",
		"switch m := n; {\n\tdefault:\n\t\tswitch _mot := m; {\n\t\tcase _moB(12, 0, _mot == (1)):",
		"switch 1 {",
		"case _moB(14, 0, n > 3):",
		"switch _mot := v.(type) {\n\tcase nil:\n\t\t_moR(15, 1)",
		"_, _mok := _mot.(int64)",
		"default:\n\t\t_moR(15, 0)\n\t\t_moR(16, 0)\n\t\t_moR(17, 0)\n\t}",
		"case nil, error:\n\t\t_ = _moB(18, 0, x == nil) || _moB(19, 0, func() bool {",
		"case fmt.Stringer:\n\t\t_moR(18, 0)\n\t\t_moR(19, 0)\n\t\t_moR(20, 1)",
		"if r := recover(); _moB(21, 0, r != nil) {",
	} {
		if !strings.Contains(src, frag) {
			t.Errorf("schema lacks %q:\n%s", frag, src)
		}
	}

	// Without -mcdc, nothing of this is planned.
	ops, _ := ParseOps("all")
	res, err = Generate(dir, []string{"."}, Options{Ops: ops}, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if src := overlayOf(res, "m.go"); len(res.Decisions)+len(res.SkippedDecisions) > 0 || strings.Contains(src, "_mot") || strings.Contains(src, "_moB(1") {
		t.Errorf("decisions without -mcdc: %+v", res.Decisions)
	}
}

func overlayOf(res *Result, name string) string {
	for path, b := range res.Overlay {
		if filepath.Base(path) == name {
			return string(b)
		}
	}
	return ""
}

// In diff mode, only the selected cases are probed: a switch with tag still
// compares the others to its copy of the tag, a type switch still tests the
// types before a selected one, and a clause of unselected types gets no tests.
func TestGenerateSingleConditionsSelected(t *testing.T) {
	dir := writeSingleModule(t)
	lines := map[int]bool{46: true, 66: true, 72: true} // case 1, int64, fmt.Stringer
	sel := func(m Mutant) bool { return strings.HasSuffix(m.File, "m.go") && lines[m.Line] }
	res, err := Generate(dir, []string{"."}, Options{Ops: map[Op]bool{}, MCDC: true, Selected: sel}, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range res.Decisions {
		got = append(got, d.Expr)
	}
	if want := "m == 1; v.(type) == int64; v.(type) == fmt.Stringer"; strings.Join(got, "; ") != want {
		t.Fatalf("decisions %q, want %s", got, want)
	}
	src := overlayOf(res, "m.go")
	for _, frag := range []string{
		"case _moB(12, 0, _mot == (1)):\n\t\t\treturn \"monday\"\n\t\tcase _mot == (2):",
		"switch n {",
		"_mok\n\t\t}() || _moB(17, 0,",
		"switch x := v.(type) {\n\tcase nil, error:\n\t\treturn",
		"case fmt.Stringer:\n\t\t_moR(20, 1)",
	} {
		if !strings.Contains(src, frag) {
			t.Errorf("schema lacks %q:\n%s", frag, src)
		}
	}
	if strings.Count(src, "_moR(1") != 1 || !strings.Contains(src, "_moR(17, 0)") {
		t.Errorf("unselected types recorded:\n%s", src)
	}
}

func TestProbeCall(t *testing.T) {
	for src, want := range map[string]int{
		"_moD(1, x, &v)": 1,
		"_moB(2, 0, x)":  2,
		"_moR(3, 1)":     3,
		"_moB(4, x)":     -1,
		"_moR(5, 1, 2)":  -1,
		"_moD(6, x)":     -1,
		"_moX(7, 0, x)":  -1,
		"f.g(8, 0, x)":   -1,
		"_moB(n, 0, x)":  -1,
		"x":              -1,
	} {
		e, err := parser.ParseExpr(src)
		if err != nil {
			t.Fatal(err)
		}
		id, ok := probeCall(e)
		if !ok {
			id = -1
		}
		if id != want {
			t.Errorf("%s: %d, want %d", src, id, want)
		}
	}
}
