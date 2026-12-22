package mutant

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestChangedLines(t *testing.T) {
	dir := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.autocrlf=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	lines := strings.Split("1 2 3 4 5 6 7 8 9", " ")
	write("mod/a.go", strings.Join(lines, "\n")+"\n")
	write("mod/gone.go", "x\n")
	write("mod/a_test.go", "x\n")
	write("mod/ä b.go", "x\n")
	write("outside.go", "x\n")
	run("init", "-q")
	run("add", ".")
	run("commit", "-q", "-m", "start")

	lines[1] = "two"             // one line changed
	lines[4] = "five\n++ b/b.go" // one line became two, one of which looks like a header in the diff
	write("mod/a.go", strings.Join(append(lines[:7:7], lines[8:]...), "\n")+"\n")
	write("mod/a_test.go", "y\n")
	write("mod/ä b.go", "y\n")
	write("mod/new ö.go", "a\nb\n")
	run("config", "diff.mnemonicPrefix", "true")
	write("mod/new.txt", "a\n")
	write("outside.go", "y\n")
	if err := os.Remove(filepath.Join(dir, "mod/gone.go")); err != nil {
		t.Fatal(err)
	}

	got, err := ChangedLines(filepath.Join(dir, "mod"), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	in := func(name string) string { return canonical(filepath.Join(dir, "mod", name)) }
	want := Changes{
		in("a.go"):     {{2, 2}, {5, 6}, {8, 8}}, // the last one a deletion after line 8
		in("ä b.go"):   {{1, 1}},
		in("new ö.go"): {{1, math.MaxInt}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
	if n := got.Lines(); n != 6 {
		t.Errorf("%d lines, want 6", n)
	}
	for _, tc := range []struct {
		from, to int
		want     bool
	}{{1, 1, false}, {1, 2, true}, {2, 4, true}, {3, 4, false}, {3, 5, true}, {6, 7, true}, {7, 7, false}, {1, 9, true}} {
		if m := (Mutant{File: filepath.Join(dir, "mod", "a.go"), Line: tc.from, EndLine: tc.to}); got.Touches(m) != tc.want {
			t.Errorf("lines %d-%d: touched %t", tc.from, tc.to, !tc.want)
		}
	}

	if _, err := ChangedLines(dir, "no-such-ref"); err == nil || !strings.Contains(err.Error(), "no-such-ref") {
		t.Errorf("unknown ref: %v", err)
	}
	if _, err := ChangedLines(t.TempDir(), "HEAD"); err == nil {
		t.Error("no error outside a repository")
	}
}
