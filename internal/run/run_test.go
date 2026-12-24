package run

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/WayneNani/mutonce/internal/mutant"
)

func runExample(t *testing.T, mode string, limit int) *Report {
	t.Helper()
	dir, err := filepath.Abs("../../example")
	if err != nil {
		t.Fatal(err)
	}
	ops, _ := mutant.ParseOps("all")
	rep, err := Run(Config{
		Dir:           dir,
		Patterns:      []string{"./..."},
		Ops:           ops,
		Mode:          mode,
		Workers:       runtime.NumCPU(),
		TimeoutFactor: 10,
		Limit:         limit,
	})
	if err != nil {
		t.Fatalf("Run(%s): %v", mode, err)
	}
	if len(rep.BaselineFailures) > 0 {
		t.Fatalf("tests fail without mutation: %v", rep.BaselineFailures)
	}
	for _, o := range rep.Outcomes {
		if o.Status == Error {
			t.Errorf("mutant #%d: %s", o.ID, o.Detail)
		}
	}
	return rep
}

func find(t *testing.T, rep *Report, fn, orig, mutated string) Outcome {
	t.Helper()
	for _, o := range rep.Outcomes {
		if o.Func == fn && o.Original == orig && o.Mutated == mutated {
			return o
		}
	}
	t.Fatalf("no mutant %q → %q in %s", orig, mutated, fn)
	return Outcome{}
}

func TestExample(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the example module")
	}
	rep := runExample(t, "schema", 0)

	for _, tc := range []struct {
		fn, orig, mutated string
		want              Status
	}{
		// The tests never probe the discount boundary.
		{"Discount", "total >= 10000", "total > 10000", Survived},
		// Removing the halving turns the loop into an endless one.
		{"Batches", "n /= 2", "statement removed", Timeout},
		// Appending forever must hit the memory limit, not the machine.
		{"Repeat", "i <= n", "true", Memory},
		// Go-specific: a swallowed error and a select that blocks.
		{"(*Store).Take", "return ErrInsufficient", "return nil", Killed},
		{"TryNotify", "select { … default: … }", "default clause removed", Killed},
		// mathx has no tests; pricing's tests reach it.
		{"Clamp", "func Clamp", "returns zero values", Killed},
		// Short-circuit: the original must not dereference nil.
		{"Positive", "n != nil && n.Val > 0", "n.Val > 0", Killed},
		// Never called by any test.
		{"Max", "func Max", "returns zero values", NotCovered},
	} {
		if got := find(t, rep, tc.fn, tc.orig, tc.mutated); got.Status != tc.want {
			t.Errorf("%s: %s → %s: %s (by %s, %s), want %s", tc.fn, tc.orig, tc.mutated, got.Status, got.KilledBy, got.Detail, tc.want)
		}
	}
	if len(rep.Excluded) == 0 {
		t.Error("expected the type-check filter to drop the returns in Sign")
	}

	// notePath mutated to "" writes ".tmp" into the working directory: in
	// the sandbox, reported, and not in the example itself.
	if !slices.Contains(rep.SideEffects, filepath.Join("tricky", ".tmp")) {
		t.Errorf("side effect not reported: %v", rep.SideEffects)
	}
	if _, err := os.Stat("../../example/tricky/.tmp"); err == nil {
		t.Error("mutant left tricky/.tmp in the example")
	}
}

// The parts of a sharded run together are the whole run, each mutant once.
func TestShards(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the example module")
	}
	ops, err := mutant.ParseOps("ERR,LCR")
	if err != nil {
		t.Fatal(err)
	}
	ids := func(part, parts int) []int {
		rep, err := Run(Config{Dir: "../../example", Patterns: []string{"./..."}, Ops: ops, Workers: 4, TimeoutFactor: 5, MemFactor: 4, Shard: part, Shards: parts})
		if err != nil {
			t.Fatal(err)
		}
		var ids []int
		for _, o := range rep.Outcomes {
			ids = append(ids, o.ID)
		}
		return ids
	}
	all, one, two := ids(0, 0), ids(1, 2), ids(2, 2)
	if len(all) < 4 || len(one)-len(two) > 1 || len(one) < len(two) {
		t.Errorf("%d mutants in parts of %d and %d", len(all), len(one), len(two))
	}
	if got := slices.Sorted(slices.Values(append(one, two...))); !slices.Equal(got, all) {
		t.Errorf("the parts have the mutants %v, want %v", got, all)
	}
}

// The diff mode only mutates code on changed lines.
func TestDiff(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the example module")
	}
	src, _ := filepath.Abs("../../example")
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "start")

	file := filepath.Join(dir, "pricing", "pricing.go")
	data, _ := os.ReadFile(file)
	changed := strings.Replace(string(data), "case total >= 10000:", "case total >= 10_000:", 1)
	if err := os.WriteFile(file, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}

	ops, _ := mutant.ParseOps("all")
	rep, err := Run(Config{Dir: dir, Patterns: []string{"./..."}, Ops: ops, Mode: "schema",
		Workers: runtime.NumCPU(), TimeoutFactor: 5, Diff: "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.DiffFiles != 1 || rep.DiffLines != 1 {
		t.Errorf("diff: %d files, %d lines; want 1, 1", rep.DiffFiles, rep.DiffLines)
	}
	got := map[string]bool{}
	for _, o := range rep.Outcomes {
		if o.File != file {
			t.Errorf("mutant outside the diff: %s:%d %s", o.File, o.Line, o.Original)
		}
		got[o.Original+" → "+o.Mutated] = true
	}
	for _, want := range []string{
		"total >= 10_000 → total > 10_000",    // on the changed line
		"func Discount → returns zero values", // the function containing it
	} {
		if !got[want] {
			t.Errorf("missing mutant %q; got %v", want, got)
		}
	}
	if rep.Unselected == 0 {
		t.Error("no mutants were left out")
	}
}

// mathx has no tests of its own. Mutated alone, all its mutants are
// uncovered; with the tests of the whole module, pricing's tests reach it.
func TestTestPatterns(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the example module")
	}
	dir, _ := filepath.Abs("../../example")
	ops, _ := mutant.ParseOps("RET")
	zaehle := func(rep *Report) (covered int) {
		for _, o := range rep.Outcomes {
			if o.Status != NotCovered {
				covered++
			}
		}
		return
	}
	cfg := Config{Dir: dir, Patterns: []string{"./internal/mathx"}, Ops: ops, Mode: "schema", Workers: runtime.NumCPU()}
	allein, err := Run(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.TestPatterns = []string{"./..."}
	mitAllen, err := Run(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(allein.Outcomes) == 0 || zaehle(allein) != 0 {
		t.Errorf("mathx alone: %d mutants, %d covered; want all uncovered", len(allein.Outcomes), zaehle(allein))
	}
	if zaehle(mitAllen) == 0 || mitAllen.Binaries < 3 {
		t.Errorf("with -tests ./...: %d covered in %d binaries", zaehle(mitAllen), mitAllen.Binaries)
	}
}

// A test that checks only on every other run makes its mutant flaky.
func TestRecheckFlaky(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a module")
	}
	dir := t.TempDir()
	// The counter lives outside the module: the sandbox removes files a run
	// leaves in the package directory, which would reset it every time.
	zaehler := strconv.Quote(filepath.Join(t.TempDir(), "count"))
	files := map[string]string{
		"go.mod":  "module flaky\n\ngo 1.24\n",
		"pick.go": "package flaky\n\nfunc Pick() int { return 1 }\n",
		"pick_test.go": `package flaky

import (
	"os"
	"strconv"
	"testing"
)

// Counts its runs in a file and only checks on odd ones.
func TestPick(t *testing.T) {
	b, _ := os.ReadFile(` + zaehler + `)
	n, _ := strconv.Atoi(string(b))
	n++
	os.WriteFile(` + zaehler + `, []byte(strconv.Itoa(n)), 0o644)
	if n%2 == 1 && Pick() != 1 {
		t.Fatal("wrong pick")
	}
}
`,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ops, _ := mutant.ParseOps("RET")
	rep, err := Run(Config{Dir: dir, Patterns: []string{"./..."}, Ops: ops, Mode: "schema", Workers: 1, Recheck: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Outcomes) != 1 || rep.Outcomes[0].Status != Flaky {
		t.Fatalf("outcomes = %+v, want one FLAKY", rep.Outcomes)
	}
}

// The schema must behave exactly like separately compiled mutants.
func TestSchemaMatchesNaive(t *testing.T) {
	if testing.Short() {
		t.Skip("builds one binary per mutant")
	}
	const sample = 20
	schema := runExample(t, "schema", sample)
	naive := runExample(t, "naive", sample)
	want := map[int]Status{}
	for _, o := range naive.Outcomes {
		want[o.ID] = o.Status
	}
	compared := 0
	for _, o := range schema.Outcomes {
		if o.Status == NotCovered {
			continue
		}
		compared++
		if want[o.ID] != o.Status {
			t.Errorf("mutant #%d %s → %s: schema %s, naive %s", o.ID, o.Original, o.Mutated, o.Status, want[o.ID])
		}
	}
	if compared != sample {
		t.Errorf("compared %d mutants, want %d", compared, sample)
	}
}

func TestRuntimeFault(t *testing.T) {
	// Shortened from Go 1.27 at its memory limit.
	gcCrash := "SIGSEGV: segmentation violation\nPC=0x43231c m=8 sigcode=1 addr=0x0\n\n" +
		"goroutine 0 gp=0x1a23a3184960 m=8 mp=0x1a23a3181008 [idle]:\n" +
		"runtime.(*spanQueue).tryDrain(0x400?, 0x70cd88?, 0xa3241800?)\n\t/go/src/runtime/mgcmark_greenteagc.go:520 +0x5c\n"
	userCrash := "SIGSEGV: segmentation violation\nPC=0x4a1b2c m=0 sigcode=1 addr=0x8\n\n" +
		"goroutine 18 gp=0xc000102380 m=0 mp=0x7a5b20 [running]:\n" +
		"example.com/shop/tricky.Positive(0x0)\n\t/src/tricky/tricky.go:39 +0x1c\n"
	for _, tc := range []struct {
		name   string
		code   int
		output string
		want   bool
	}{
		{"gc crash", 2, gcCrash, true},
		{"crash in user code", 2, userCrash, false},
		{"failing test", 2, "--- FAIL: TestX (0.00s)\n" + gcCrash, false},
		{"ordinary failure", 1, gcCrash, false},
		{"panic", 2, "panic: boom\n\ngoroutine 1 [running]:\nruntime.gopanic()\n", false},
	} {
		if got := runtimeFault(tc.code, []byte(tc.output)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A timeout reports the peak memory, which tells a hang from a runaway
// that was still growing towards its limit.
func TestClassifyTimeoutMemory(t *testing.T) {
	g := group{bin: &binary{pkg: mutant.PkgInfo{Path: "p"}}}
	var out Outcome
	classify(&out, g, testRun{timedOut: true, maxRSS: 300 << 20, limit: 512 << 20})
	if out.Status != Timeout || out.Detail != "peak memory 300 MiB of a 512 MiB limit" {
		t.Errorf("%s: %q", out.Status, out.Detail)
	}
	out = Outcome{}
	classify(&out, g, testRun{timedOut: true})
	if out.Status != Timeout || out.Detail != "" {
		t.Errorf("without peak: %s: %q", out.Status, out.Detail)
	}
}

// Reaching the memory limit wins over the timeout: on Windows a process can
// hang after crashing at its limit until the timeout ends it.
func TestSettle(t *testing.T) {
	for _, tc := range []struct {
		timedOut, exceeded bool
		err                error
		oom, timeout, pass bool
		exit               string
	}{
		{timedOut: true, exceeded: true, oom: true, exit: "reached its memory limit and did not exit until the timeout"},
		{exceeded: true, err: errors.New("x"), oom: true},
		{timedOut: true, timeout: true},
		{pass: true},
	} {
		var run testRun
		settle(&run, tc.timedOut, tc.exceeded, tc.err)
		if run.oom != tc.oom || run.timedOut != tc.timeout || run.passed != tc.pass || run.exit != tc.exit {
			t.Errorf("timedOut %t, exceeded %t: %+v", tc.timedOut, tc.exceeded, run)
		}
	}
}

// A test that does not compile ends the run with the compiler's message.
func TestBuildError(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":    "module broken\n\ngo 1.21\n",
		"a.go":      "package broken\n\nfunc Positive(n int) bool { return n > 0 }\n",
		"a_test.go": "package broken\n\nimport \"testing\"\n\nfunc TestPositive(t *testing.T) { Positive(\"1\") }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ops, err := mutant.ParseOps("all")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Run(Config{Dir: dir, Patterns: []string{"./..."}, Ops: ops, Workers: 1})
	if rep != nil || err == nil || !strings.Contains(err.Error(), "a_test.go") {
		t.Errorf("report %v, error %v; want only the compiler's message", rep, err)
	}
}

// TestTemporaryFiles: what stopped, crashed and careless tests leave in their
// temporary directory is gone when the next one starts, read-only directories
// included.
func TestTemporaryFiles(t *testing.T) {
	dir, tmp := t.TempDir(), t.TempDir()
	for name, src := range map[string]string{
		"go.mod": "module leaves\n\ngo 1.21\n",
		"a.go":   "package leaves\n\nfunc Positive(n int) bool { return n > 0 }\n",
		"a_test.go": `package leaves

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPositive(t *testing.T) {
	dir, err := os.MkdirTemp("", "left")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if all, _ := filepath.Glob(filepath.Join(os.TempDir(), "..", "*", "left*")); len(all) != 1 {
		_ = os.WriteFile(os.Getenv("LEAVES_SEEN"), nil, 0o600)
	}
	if !Positive(1) || Positive(0) {
		os.Exit(2)
	}
}
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, tmp)
	}
	seen := filepath.Join(t.TempDir(), "seen")
	t.Setenv("LEAVES_SEEN", seen)
	ops, err := mutant.ParseOps("all")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Run(Config{Dir: dir, Patterns: []string{"./..."}, Ops: ops, Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Covered == 0 {
		t.Error("no mutant ran")
	}
	if _, err := os.Stat(seen); err == nil {
		t.Error("a test process saw the files of an earlier one")
	}
	left, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		if !strings.HasPrefix(e.Name(), "go-build") { // the go command's own
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

// A module below a symlink, as in every temporary directory on macOS:
// the go command must see it under the path the overlay uses, or it builds
// the tests without the mutants.
func TestSymlinkedModule(t *testing.T) {
	dir := t.TempDir()
	mod, link := filepath.Join(dir, "real", "mod"), filepath.Join(dir, "link")
	if err := os.MkdirAll(mod, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{
		"go.mod":    "module linked\n\ngo 1.21\n",
		"a.go":      "package linked\n\nfunc Positive(n int) bool { return n > 0 }\n",
		"a_test.go": "package linked\n\nimport \"testing\"\n\nfunc TestPositive(t *testing.T) {\n\tif !Positive(1) || Positive(0) {\n\t\tt.Fatal()\n\t}\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(mod, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Dir(mod), link); err != nil {
		t.Skip("symlinks are not available: ", err)
	}
	ops, err := mutant.ParseOps("all")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Run(Config{Dir: filepath.Join(link, "mod"), Patterns: []string{"./..."}, Ops: ops, Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Covered == 0 || rep.Covered != len(rep.Outcomes) {
		t.Errorf("%d of %d mutants covered, want all", rep.Covered, len(rep.Outcomes))
	}
}

// A test that fails without a mutant is reported with the reason.
func TestBaselineReason(t *testing.T) {
	dir := writeModule(t, map[string]string{
		"go.mod": "module reason\n\ngo 1.21\n",
		"a.go":   "package reason\n\nfunc Positive(n int) bool { return n > 0 }\n",
		"a_test.go": `package reason

import "testing"

func TestSub(t *testing.T) {
	t.Run("inner", func(t *testing.T) { t.Fatal("no database") })
}

func TestPanic(t *testing.T) { panic("boom") }

func TestGood(t *testing.T) { Positive(1) }
`,
	})
	rep := runModule(t, dir)
	if want := []string{"reason.TestPanic", "reason.TestSub"}; !slices.Equal(rep.BaselineFailures, want) {
		t.Fatalf("failures %v, want %v", rep.BaselineFailures, want)
	}
	var out strings.Builder
	rep.Print(&out, false)
	for test, want := range map[string]string{"reason.TestPanic": "panic: boom", "reason.TestSub": "a_test.go:6: no database"} {
		if got := rep.BaselineReasons[test]; !strings.HasPrefix(got, want) || !strings.Contains(out.String(), got) {
			t.Errorf("%s: reason %q, want %q, also in the report", test, got, want)
		}
	}
}

func TestFailure(t *testing.T) {
	for _, tc := range []struct {
		run  testRun
		want string
	}{
		{testRun{err: errors.New("no such directory\nmore")}, "no such directory"},
		{testRun{timedOut: true}, "still running after 10m0s"},
		{testRun{oom: true, limit: 1 << 30}, "exceeded the memory limit of 1024 MiB (see -mem-budget)"},
		{testRun{output: []byte("--- FAIL: TestX (0.00s)\nFAIL\n"), exit: "exit status 1"}, "exit status 1"},
		{testRun{exit: "exit status 3"}, "exit status 3"},
	} {
		if got := tc.run.failure(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.run, got, tc.want)
		}
	}
}
