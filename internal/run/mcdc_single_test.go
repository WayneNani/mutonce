package run

import (
	"strings"
	"testing"

	"github.com/WayneNani/mutonce/internal/mutant"
)

// singleSrc holds decisions with a single condition in every place gobco
// counts. The tests check every result, so a probe that changes behaviour
// shows up as a baseline failure.
const singleSrc = `package single

import (
	"errors"
	"fmt"
	"io"
)

type Flag bool

const debug = false

const limit = 3 > 2 // constant: no decision

var errBoom = errors.New("boom")

// Big is a comparison at package level.
var Big = len(errBoom.Error()) > 3

func Check(err error) string {
	if err != nil {
		return "err"
	}
	return "ok"
}

func Count(n int) int {
	c := 0
	for i := 0; i < n; i++ {
		c++
	}
	return c
}

func Debug() bool {
	if debug { // constant: no decision
		return true
	}
	return false
}

func Eq(a, b int) bool  { return a == b }
func Not(ok bool) bool  { return !ok }
func NotNot(ok bool) bool { return !!ok }

func Assign(a, b int) bool {
	x := a < b
	return x
}

func id(b bool) bool { return b }

func Arg(a, b int) bool { return id(a != b) }

// Inner holds a comparison inside a condition of another decision.
func Inner(a, b int, c bool) bool { return id(a == b) && c }

func Less(a, b int) Flag   { return a < b }
func Flip(f Flag) Flag     { return !f }

func Grade(n int) string {
	switch {
	case n >= 90:
		return "A"
	case n >= 50:
		return "B"
	}
	return "C"
}

// calls counts evaluations of the tag, which must happen once.
var calls int

func tag(n int) int { calls++; return n }

func Day(n int) string {
	switch tag(n) {
	case 0, 6:
		return "weekend"
	case 1:
		return "monday"
	default:
		return "weekday"
	}
}

// Labeled has an init statement, a label and fallthrough.
func Labeled(n int) (out string) {
L:
	switch m := n * 2; m {
	case 2:
		out += "two "
		fallthrough
	case 4:
		out += "small"
		if n == 2 {
			break L
		}
		out += "!"
	case 100:
		for {
			break L
		}
	}
	return out
}

// Const has a constant tag: only cases that are not constant count.
func Const(x int) bool {
	switch 1 {
	case 1:
	}
	switch true {
	case x > 0:
		return true
	}
	return false
}

func Kind(v any) string {
	switch x := v.(type) {
	case nil:
		return "nil"
	case int, int64:
		return fmt.Sprint("int ", x)
	case error:
		return "error " + x.Error()
	default:
		return "other"
	}
}

// Unbound has no binding, a multi-type clause and no default.
func Unbound(r io.Reader) (s string) {
	switch r.(type) {
	case io.ReadCloser, io.ReadSeeker:
		s = "rich"
	case nil:
		s = "nil"
	}
	return s
}

// Recovered compares recover() in place, which keeps it working.
func Recovered() (msg string) {
	defer func() {
		if r := recover(); r != nil {
			msg = fmt.Sprint(r)
		}
	}()
	panic("boom")
}

func Generic[T comparable](x, y T) bool { return x != y }
`

const singleTest = `package single

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestSingle(t *testing.T) {
	if !Big || Check(nil) != "ok" || Check(errBoom) != "err" {
		t.Error("Check")
	}
	if Count(3) != 3 || Debug() || !Eq(1, 1) || Not(true) || !NotNot(true) {
		t.Error("basic")
	}
	if !Assign(1, 2) || !Arg(1, 2) || Inner(1, 2, true) {
		t.Error("assign")
	}
	if !Less(1, 2) || Less(2, 1) || !Flip(false) {
		t.Error("named")
	}
	if Grade(95) != "A" || Grade(60) != "B" || Grade(10) != "C" {
		t.Error("Grade")
	}
	calls = 0
	if Day(0) != "weekend" || Day(6) != "weekend" || Day(3) != "weekday" || calls != 3 {
		t.Errorf("Day, %d tag calls", calls)
	}
	if Labeled(1) != "two small!" || Labeled(2) != "small" || Labeled(50) != "" || Labeled(3) != "" {
		t.Errorf("Labeled: %q %q %q", Labeled(1), Labeled(2), Labeled(50))
	}
	if !Const(1) || Const(-1) {
		t.Error("Const")
	}
	if Kind(nil) != "nil" || Kind(int64(2)) != "int 2" || Kind(errors.New("x")) != "error x" || Kind("s") != "other" {
		t.Error("Kind")
	}
	f, _ := os.Open(os.DevNull)
	defer f.Close()
	if Unbound(f) != "rich" || Unbound(nil) != "nil" || Unbound(strings.NewReader("")) != "rich" {
		t.Error("Unbound")
	}
	if Recovered() != "boom" {
		t.Error("Recovered")
	}
	if !Generic(1, 2) || Generic("a", "a") {
		t.Error("Generic")
	}
}
`

func TestMCDCSingleConditions(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a module")
	}
	dir := writeModule(t, map[string]string{
		"go.mod":         "module single\n\ngo 1.24\n",
		"single.go":      singleSrc,
		"single_test.go": singleTest,
	})
	for _, opsArg := range []string{"none", "all"} {
		t.Run("ops="+opsArg, func(t *testing.T) {
			ops, _ := mutant.ParseOps(opsArg)
			rep, err := Run(Config{Dir: dir, Patterns: []string{"./..."}, Ops: ops, Mode: "schema", Workers: 2, MCDC: true})
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.BaselineFailures) > 0 {
				t.Fatalf("the probes change behaviour: %v", rep.BaselineFailures)
			}
			for _, o := range rep.Outcomes {
				if o.Status == Error {
					t.Errorf("mutant #%d: %s", o.ID, o.Detail)
				}
			}
			if len(rep.MCDCSkipped) > 0 {
				t.Errorf("decisions not measured: %+v", rep.MCDCSkipped)
			}
			// Expression of each decision -> values seen: "TF" both, "T" only
			// true, "F" only false, "" never evaluated.
			want := map[string]string{
				`len(errBoom.Error()) > 3`:  "T",
				"err != nil":                "TF",
				"i < n":                     "TF",
				"a == b":                    "TF", // Eq and Inner
				"!ok":                       "T",  // the condition ok
				"!!ok":                      "T",
				"a < b":                     "TF", // Assign and Less
				"a != b":                    "T",
				"id(a == b) && c":           "", // two conditions, checked below
				"!f":                        "F",
				"n >= 90":                   "TF",
				"n >= 50":                   "TF",
				"tag(n) == 0":               "TF",
				"tag(n) == 6":               "TF",
				"tag(n) == 1":               "F",
				"m == 2":                    "TF",
				"m == 4":                    "TF",
				"m == 100":                  "TF",
				"n == 2":                    "TF",
				"true == x > 0":             "TF",
				"x > 0":                     "TF",
				"v.(type) == nil":           "TF",
				"v.(type) == int":           "F",
				"v.(type) == int64":         "TF",
				"v.(type) == error":         "TF",
				"r.(type) == io.ReadCloser": "TF",
				"r.(type) == io.ReadSeeker": "TF",
				"r.(type) == nil":           "T",
				"r != nil":                  "T",
				"x != y":                    "TF",
			}
			got := map[string]string{}
			for _, d := range rep.MCDC {
				if len(d.Conditions) != 1 {
					got[d.Expr] = ""
					continue
				}
				c := d.Conditions[0]
				s := got[d.Expr]
				if c.SeenTrue && !strings.Contains(s, "T") {
					s = "T" + s
				}
				if c.SeenFalse && !strings.Contains(s, "F") {
					s += "F"
				}
				got[d.Expr] = s
				if (d.Covered == 1) != (c.SeenTrue && c.SeenFalse) {
					t.Errorf("%s: covered %d with %+v", d.Expr, d.Covered, c)
				}
			}
			for expr, w := range want {
				if g, ok := got[expr]; !ok {
					t.Errorf("no decision %q", expr)
				} else if g != w {
					t.Errorf("%s: seen %q, want %q", expr, g, w)
				}
			}
			for expr := range got {
				if _, ok := want[expr]; !ok {
					t.Errorf("unexpected decision %q", expr)
				}
			}
			var out strings.Builder
			rep.Print(&out, true)
			for _, line := range []string{
				"single.go:80  Day  tag(n) == 1  only false seen\n",
				"single.go:43  Not  !ok  (ok)  only true seen\n",
			} {
				if !strings.Contains(out.String(), line) {
					t.Errorf("report lacks %q:\n%s", line, out.String())
				}
			}
			for _, d := range rep.MCDC {
				switch d.Expr {
				case "id(a == b) && c":
					if len(d.Conditions) != 2 || d.Conditions[0].Text != "id(a == b)" {
						t.Errorf("nested decision: %+v", d.Conditions)
					}
				case "!ok":
					if s := d.Conditions[0].Suggestion; s != "ok = false → true" {
						t.Errorf("!ok: suggestion %q", s)
					}
				}
			}
		})
	}
}
