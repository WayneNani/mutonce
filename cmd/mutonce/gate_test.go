package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The baseline gate from the command line: written once, it lets the known
// mutants pass and fails on a new one, which is annotated.
func TestBaselineGate(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "mutonce")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	mod := filepath.Join(dir, "mod")
	const weak = "package m\n\nfunc Big(n int) bool { return n > 10 }\n"
	write(t, filepath.Join(mod, "go.mod"), "module m\n\ngo 1.21\n")
	write(t, filepath.Join(mod, "a.go"), weak)
	write(t, filepath.Join(mod, "a_test.go"), "package m\n\nimport \"testing\"\n\nfunc TestBig(t *testing.T) { Big(11) }\n")

	mutonce := func(wantExit int, args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Dir = mod
		cmd.Env = append(os.Environ(), "GITHUB_WORKSPACE="+dir)
		out, err := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code != wantExit {
			t.Fatalf("mutonce %v: %v, want exit code %d\n%s", args, err, wantExit, out)
		}
		return string(out)
	}

	mutonce(1, "-baseline", "known.txt") // does not exist yet
	mutonce(1, "-update-baseline")
	mutonce(1, "-update-baseline", "-baseline", "known.txt", "-limit", "1")
	mutonce(1, "-update-baseline", "-baseline", "known.txt", "-shard", "1/2")
	mutonce(1, "-ops", "none", "-mcdc", "-baseline", "known.txt")
	mutonce(0, "-update-baseline", "-baseline", "known.txt")
	if out := mutonce(0, "-baseline", "known.txt", "-github"); strings.Contains(out, "::warning") {
		t.Errorf("known mutants annotated:\n%s", out)
	}

	write(t, filepath.Join(mod, "a.go"), "package m\n\n// moved down\n"+strings.TrimPrefix(weak, "package m\n")+"\nfunc New() int { return 1 }\n")
	out := mutonce(3, "-baseline", "known.txt", "-github")
	for _, want := range []string{
		"1 undetected mutant(s) not in known.txt",
		"::warning file=mod/a.go,line=7,title=mutonce%3A no test detects this change::RET not covered: returns zero values: func New\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}
