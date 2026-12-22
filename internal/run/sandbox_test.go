package run

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/WayneNani/mutonce/internal/mutant"
)

// writeFiles creates files below dir, with their directories.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		got[filepath.ToSlash(rel)] = info.Mode().String()
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			got[filepath.ToSlash(rel)] += " " + string(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// Whatever a run does to its copy is undone and reported.
func TestSandboxRestore(t *testing.T) {
	mod := t.TempDir()
	writeFiles(t, mod, map[string]string{
		"go.mod":              "module m\n",
		"pkg/testdata/a.txt":  "a",
		"pkg/testdata/b.txt":  "b",
		"pkg/testdata/d/c.go": "c",
		"other/x.txt":         "x",
	})
	s, err := newSandboxes(context.Background(), mod, t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(mod, "pkg")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var want map[string]string
	s.run(pkg, func(dir string) testRun {
		want = snapshot(t, filepath.Dir(dir))
		return testRun{}
	})
	if got := s.sideEffects(); len(got) != 0 {
		t.Errorf("side effects of an idle run: %v", got)
	}
	for _, tc := range []struct {
		name    string
		do      func(dir string)
		effects []string
	}{
		{"added", func(dir string) { writeFiles(t, dir, map[string]string{"new/deep.txt": "n", "testdata/d/n.txt": "n"}) }, []string{"pkg/new", "pkg/testdata/d/n.txt"}},
		{"deleted", func(dir string) { must(os.Remove(filepath.Join(dir, "testdata/a.txt"))) }, []string{"pkg/testdata/a.txt"}},
		{"changed, same size", func(dir string) { writeFiles(t, dir, map[string]string{"testdata/a.txt": "z"}) }, []string{"pkg/testdata/a.txt"}},
		{"tree deleted", func(dir string) { must(os.RemoveAll(filepath.Join(dir, "testdata/d"))) }, []string{"pkg/testdata/d", "pkg/testdata/d/c.go"}},
		{"file for a directory", func(dir string) {
			must(os.RemoveAll(filepath.Join(dir, "testdata/d")))
			writeFiles(t, dir, map[string]string{"testdata/d": "file"})
		}, []string{"pkg/testdata/d", "pkg/testdata/d/c.go"}},
		{"outside the package", func(dir string) { must(os.Remove(filepath.Join(dir, "../other/x.txt"))) }, []string{"other/x.txt"}},
		{"added and removed", func(dir string) {
			writeFiles(t, dir, map[string]string{"tmp": "t"})
			must(os.Remove(filepath.Join(dir, "tmp")))
		}, []string{}},
	} {
		s.effects = map[string]bool{}
		s.run(pkg, func(dir string) testRun { tc.do(dir); return testRun{} })
		got := s.sideEffects()
		for i := range got {
			got[i] = filepath.ToSlash(got[i])
		}
		if !slices.Equal(got, tc.effects) {
			t.Errorf("%s: side effects %v, want %v", tc.name, got, tc.effects)
		}
		s.run(pkg, func(dir string) testRun {
			got := snapshot(t, filepath.Dir(dir))
			if len(got) != len(want) {
				t.Errorf("%s: %d entries left, want %d: %v", tc.name, len(got), len(want), got)
			}
			for p, v := range want {
				if got[p] != v {
					t.Errorf("%s: %s is %q, want %q", tc.name, p, got[p], v)
				}
			}
			return testRun{}
		})
	}
	if got := snapshot(t, mod); len(got) != len(want) {
		t.Errorf("the module itself changed: %v", got)
	}
}

func runModule(t *testing.T, dir string) *Report {
	t.Helper()
	ops, err := mutant.ParseOps("all")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Run(Config{Dir: dir, Patterns: []string{"./..."}, Ops: ops, Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// A mutant that deletes a fixture must not fail the tests of later mutants.
func TestDeletedFixture(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":              "module fixture\n\ngo 1.21\n",
		"testdata/golden.txt": "golden",
		"a.go": `package fixture

import "os"

func Clean(name string) {
	if name == "golden.txt" {
		return
	}
	os.Remove("testdata/" + name)
}
`,
		"b.go": "package fixture\n\nfunc Big(n int) bool { return n > 10 }\n",
		"a_test.go": `package fixture

import (
	"os"
	"testing"
)

func TestClean(t *testing.T) {
	Clean("golden.txt")
	if _, err := os.Stat("testdata/golden.txt"); err != nil {
		t.Fatal(err)
	}
}

func TestBig(t *testing.T) {
	if _, err := os.Stat("testdata/golden.txt"); err != nil {
		t.Fatal(err)
	}
	Big(11)
}
`,
	})
	rep := runModule(t, dir)
	killed := 0
	for _, o := range rep.Outcomes {
		if o.Func == "Clean" && o.Status == Killed {
			killed++
		}
		if o.Func == "Big" && o.Status != Survived {
			t.Errorf("%s → %s: %s by %s, want SURVIVED", o.Original, o.Mutated, o.Status, o.KilledBy)
		}
	}
	if killed == 0 {
		t.Error("no mutant deleted the fixture")
	}
	if want := []string{filepath.Join("testdata", "golden.txt")}; !slices.Equal(rep.SideEffects, want) {
		t.Errorf("side effects %v, want %v", rep.SideEffects, want)
	}
}

// Symbolic links work in the copies as in the module: the module directory
// itself may be one, and relative links may lead out of the module.
func TestSandboxSymlinks(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"shared/out.txt": "out",
		"mod/go.mod":     "module links\n\ngo 1.21\n",
		"mod/in.txt":     "in",
		"mod/a.go":       "package links\n\nfunc Positive(n int) bool { return n > 0 }\n",
		"mod/a_test.go": `package links

import (
	"os"
	"testing"
)

func TestPositive(t *testing.T) {
	for _, name := range []string{"out", "in"} {
		if b, err := os.ReadFile("sub/" + name); err != nil || string(b) != name {
			t.Fatal(string(b), err)
		}
	}
	if !Positive(1) || Positive(0) {
		t.Fatal()
	}
}
`,
	})
	mod := filepath.Join(dir, "mod")
	if err := os.Mkdir(filepath.Join(mod, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		filepath.Join(mod, "sub", "out"): filepath.FromSlash("../../shared/out.txt"),
		filepath.Join(mod, "sub", "in"):  filepath.FromSlash("../in.txt"),
		filepath.Join(dir, "link"):       "mod",
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Skip("symlinks are not available: ", err)
		}
	}
	for _, name := range []string{"mod", "link"} {
		rep := runModule(t, filepath.Join(dir, name))
		if rep.Covered == 0 || rep.Covered != len(rep.Outcomes) {
			t.Errorf("%s: %d of %d mutants covered, want all; %v", name, rep.Covered, len(rep.Outcomes), rep.BaselineFailures)
		}
	}
}
