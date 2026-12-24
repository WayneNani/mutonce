// Package run builds the schema test binaries once, records which test
// reaches which mutation point, and executes every mutant as a separate
// process of an already built binary.
package run

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/WayneNani/mutonce/internal/mutant"
)

// Config controls a run.
type Config struct {
	Dir           string // module directory
	Patterns      []string
	Ops           map[mutant.Op]bool
	Mode          string // "schema" or "naive"
	Workers       int
	TimeoutFactor float64
	MemFactor     float64  // memory limit = factor × peak RSS without mutation
	MemBudget     int64    // bytes shared by all test processes; 0 = half the available RAM
	Limit         int      // execute only an even sample of this many covered mutants
	Diff          string   // only mutate lines changed since this git ref
	Shard, Shards int      // run only every Shards-th mutant, starting with number Shard (from 1); Shards 0: all
	TestPatterns  []string // packages whose tests run; default: the mutated ones
	Recheck       bool     // run every mutant twice and flag changing verdicts
	NoSandbox     bool     // run tests in the module itself instead of copies
	Reorder       bool     // run the last killer of a function first; no gain measured so far
	MCDC          bool     // also measure MC/DC coverage of the mutated packages
	Keep          bool
	Log           io.Writer
	Progress      io.Writer // regular progress lines of long steps; nil: none
}

// Status is the outcome of a mutant.
type Status string

const (
	Killed     Status = "KILLED"
	Timeout    Status = "TIMEOUT"
	Memory     Status = "MEMORY" // exceeded its memory limit
	Survived   Status = "SURVIVED"
	NotCovered Status = "NOT_COVERED"
	Flaky      Status = "FLAKY" // verdict changed when run again
	Error      Status = "ERROR"
)

// Outcome is the result for one mutant.
type Outcome struct {
	mutant.Mutant
	Status   Status        `json:"status"`
	Tests    int           `json:"tests"`
	KilledBy string        `json:"killedBy,omitempty"`
	Detail   string        `json:"detail,omitempty"`
	Duration time.Duration `json:"durationNs"`
}

// Phase is a timed step of the run.
type Phase struct {
	Name     string        `json:"name"`
	Duration time.Duration `json:"durationNs"`
}

// Report summarises a run.
type Report struct {
	Mode             string                  `json:"mode"`
	Dir              string                  `json:"dir"`
	Outcomes         []Outcome               `json:"outcomes"`
	Excluded         []mutant.Mutant         `json:"excluded"`
	Ignored          []mutant.Ignored        `json:"ignored,omitempty"` // by //mutonce:ignore, with reason
	Rounds           int                     `json:"rounds"`
	Binaries         int                     `json:"binaries"`
	Tests            int                     `json:"tests"`
	Covered          int                     `json:"covered"`
	Executed         int                     `json:"executed"`
	Phases           []Phase                 `json:"phases"`
	BaselineFailures []string                `json:"baselineFailures,omitempty"`
	BaselineReasons  map[string]string       `json:"baselineReasons,omitempty"` // each of BaselineFailures -> why
	MemBudget        int64                   `json:"memBudget"`
	Shard            string                  `json:"shard,omitempty"` // "1/4": the first of four parts
	Diff             string                  `json:"diff,omitempty"`
	DiffFiles        int                     `json:"diffFiles,omitempty"`
	DiffLines        int                     `json:"diffLines,omitempty"`
	Unselected       int                     `json:"unselected,omitempty"`
	SideEffects      []string                `json:"sideEffects,omitempty"` // files test runs created, changed or deleted (undone)
	MCDC             []mutant.DecisionResult `json:"mcdc,omitempty"`
	MCDCSkipped      []mutant.Decision       `json:"mcdcSkipped,omitempty"` // not measured, with reason
	MCDCPackages     []MCDCSummary           `json:"mcdcPackages,omitempty"`
	MCDCTotal        *MCDCSummary            `json:"mcdcTotal,omitempty"`
	Gate             *GateResult             `json:"gate,omitempty"` // with a -baseline file
	WorkDir          string                  `json:"workDir,omitempty"`
}

type binary struct {
	idx  int
	pkg  mutant.PkgInfo
	path string
}

type testRef struct {
	bin  *binary
	name string
	dur  time.Duration
	mem  int64 // peak RSS without mutation
}

type runner struct {
	ctx     context.Context // done once a signal asks mutonce to stop
	cfg     Config
	res     *mutant.Result
	work    string
	replace map[string]string // overlay: original path -> generated file

	// Every test process reserves its memory limit from this budget before
	// it starts, so all of them together cannot exhaust the machine. A
	// mutant that allocates without bound would otherwise take the OOM
	// killer, and with it whatever shares its cgroup.
	mem    *semaphore.Weighted
	budget int64

	killersMu sync.Mutex
	killers   map[string]testKey // file + function -> test that last killed a mutant there

	boxes *sandboxes // nil: tests run in the module itself
}

const minMemLimit = 512 << 20

// defaultMemBudget applies where the free memory cannot be determined.
const defaultMemBudget = 4 << 30

// errInterrupted ends a run that SIGINT (Ctrl-C) or SIGTERM stopped.
var errInterrupted = errors.New("interrupted")

// Run executes a complete mutation analysis. While it has a work directory,
// it handles SIGINT and SIGTERM: it stops the test processes, removes the
// directory and returns an error.
func Run(cfg Config) (result *Report, err error) {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if cfg.Progress == nil {
		cfg.Progress = io.Discard
	}
	if cfg.Workers < 1 {
		cfg.Workers = 1
	}
	if cfg.MemFactor <= 0 {
		cfg.MemFactor = 4
	}
	if cfg.TimeoutFactor <= 0 {
		cfg.TimeoutFactor = 5
	}
	budget := cfg.MemBudget
	if budget <= 0 {
		if avail, err := memAvailable(); err == nil {
			budget = avail / 2
		} else {
			budget = defaultMemBudget
			fmt.Fprintf(cfg.Log, "free memory unknown (%v), using a budget of %d MiB; set one with -mem-budget\n", err, budget>>20)
		}
	}
	if budget < minMemLimit {
		return nil, fmt.Errorf("memory budget of %d MiB is below the minimum of %d MiB per process", budget>>20, minMemLimit>>20)
	}
	start := time.Now()
	rep := &Report{Mode: cfg.Mode, Dir: cfg.Dir, MemBudget: budget}
	phase := func(name string, since time.Time) {
		rep.Phases = append(rep.Phases, Phase{name, time.Since(since)})
	}
	logf := func(format string, args ...any) { fmt.Fprintf(cfg.Log, format+"\n", args...) }

	t := time.Now()
	var inDiff func(mutant.Mutant) bool
	if cfg.Diff != "" {
		changes, err := mutant.ChangedLines(cfg.Dir, cfg.Diff)
		if err != nil {
			return nil, err
		}
		rep.Diff, rep.DiffFiles, rep.DiffLines = cfg.Diff, len(changes), changes.Lines()
		inDiff = changes.Touches
	}
	res, err := mutant.Generate(cfg.Dir, cfg.Patterns, mutant.Options{Ops: cfg.Ops, MCDC: cfg.MCDC, Selected: inDiff}, logf)
	if err != nil {
		return nil, err
	}
	phase("Schema + type check", t)
	rep.Ignored = res.Ignored
	rep.Excluded, rep.Rounds, rep.Unselected = res.Excluded, res.Rounds, res.Unselected
	rep.MCDCSkipped = res.SkippedDecisions
	logf("%d mutants in the schema, %d dropped", len(res.Mutants), len(res.Excluded))
	if cfg.Shards > 1 {
		rep.Shard = fmt.Sprintf("%d/%d", cfg.Shard, cfg.Shards)
		res.Mutants = shard(res.Mutants, cfg.Shard, cfg.Shards)
	}
	if cfg.MCDC {
		logf("%d decisions instrumented for MC/DC, %d not measured", len(res.Decisions), len(res.SkippedDecisions))
		defer rep.summarizeMCDC()
	}
	if len(res.Mutants) == 0 && len(res.Decisions) == 0 {
		rep.Phases = append(rep.Phases, Phase{"Total", time.Since(start)})
		return rep, nil
	}

	// Up to here there is nothing to clean up, so a signal may just end
	// mutonce. From now on it would leave the work directory behind, and
	// test processes too: they have process groups of their own, which a
	// Ctrl-C in the terminal does not reach. A second signal ends mutonce at
	// once, should the cleanup take too long.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)
	defer func() {
		if ctx.Err() != nil {
			result, err = nil, errInterrupted // whatever failed, failed because of the signal
		}
	}()

	work, err := os.MkdirTemp("", "mutonce-")
	if err != nil {
		return nil, err
	}
	if cfg.Keep {
		rep.WorkDir = work
	} else {
		defer removeAll(work)
	}
	r := &runner{
		ctx:     ctx,
		cfg:     cfg,
		res:     res,
		work:    work,
		replace: map[string]string{},
		mem:     semaphore.NewWeighted(budget),
		budget:  budget,
		killers: map[string]testKey{},
	}
	if !cfg.NoSandbox {
		root, err := moduleRoot(cfg.Dir)
		if err != nil {
			return nil, err
		}
		if r.boxes, err = newSandboxes(ctx, root, work, cfg.Workers); err != nil {
			return nil, fmt.Errorf("creating sandboxes: %w", err)
		}
		defer func() { rep.SideEffects = r.boxes.sideEffects() }()
	}

	t = time.Now()
	overlay, err := r.writeOverlay()
	if err != nil {
		return nil, err
	}
	testPkgs := res.Pkgs
	if len(cfg.TestPatterns) > 0 {
		if testPkgs, err = listPackages(cfg.Dir, cfg.TestPatterns); err != nil {
			return nil, err
		}
	}
	bins, err := r.buildAll(overlay, testPkgs)
	if err != nil {
		return nil, err
	}
	phase("Build test binaries", t)
	rep.Binaries = len(bins)
	logf("%d test binaries built", len(bins))

	t = time.Now()
	cov, vecs, tests, failures, err := r.record(bins)
	if err != nil {
		return nil, err
	}
	phase("Record per-test coverage", t)
	rep.Tests, rep.BaselineReasons = tests, failures
	rep.BaselineFailures = slices.Sorted(maps.Keys(failures))
	for _, d := range res.Decisions {
		rep.MCDC = append(rep.MCDC, mutant.Analyze(d, vecs[d.ID]))
	}
	if len(res.Mutants) == 0 {
		rep.Phases = append(rep.Phases, Phase{"Total", time.Since(start)})
		return rep, nil
	}

	var covered []mutant.Mutant
	for _, m := range res.Mutants {
		if len(cov[m.ID]) == 0 {
			rep.Outcomes = append(rep.Outcomes, Outcome{Mutant: m, Status: NotCovered})
		} else {
			covered = append(covered, m)
		}
	}
	rep.Covered = len(covered)
	selected := sample(covered, cfg.Limit)
	rep.Executed = len(selected)
	logf("%d mutants covered, running %d (%s)", len(covered), len(selected), cfg.Mode)

	t = time.Now()
	prog := startProgress(cfg.Progress, "mutants run", len(selected))
	outcomes := make([]Outcome, len(selected))
	var g errgroup.Group
	g.SetLimit(cfg.Workers)
	for i, m := range selected {
		g.Go(func() error {
			outcomes[i] = r.exec(m, cov[m.ID])
			if outcomes[i].Status == Survived {
				prog.survived.Add(1)
			}
			prog.done.Add(1)
			return nil
		})
	}
	_ = g.Wait() // exec reports its errors in the outcome
	prog.finish()
	phase("Run mutants", t)
	rep.Outcomes = append(rep.Outcomes, outcomes...)
	sort.Slice(rep.Outcomes, func(i, j int) bool { return rep.Outcomes[i].ID < rep.Outcomes[j].ID })
	rep.Phases = append(rep.Phases, Phase{"Total", time.Since(start)})
	return rep, nil
}

// shard returns part i of n (from 1). Neighbouring mutants, which take about
// the same time, go to different parts.
func shard(all []mutant.Mutant, i, n int) []mutant.Mutant {
	var part []mutant.Mutant
	for j := i - 1; j < len(all); j += n {
		part = append(part, all[j])
	}
	return part
}

func (r *runner) writeOverlay() (string, error) {
	dir := filepath.Join(r.work, "overlay")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	paths := make([]string, 0, len(r.res.Overlay))
	for p := range r.res.Overlay {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for i, p := range paths {
		dst := filepath.Join(dir, fmt.Sprintf("%03d-%s", i, filepath.Base(p)))
		if err := os.WriteFile(dst, r.res.Overlay[p], 0o644); err != nil {
			return "", err
		}
		r.replace[p] = dst
	}
	return writeOverlayJSON(filepath.Join(r.work, "overlay.json"), r.replace)
}

func writeOverlayJSON(path string, replace map[string]string) (string, error) {
	data, err := json.MarshalIndent(map[string]any{"Replace": replace}, "", "  ")
	if err != nil {
		return "", err
	}
	return path, os.WriteFile(path, data, 0o644)
}

// buildAll builds one test binary per package that has tests. Each binary
// contains the schema of every mutated package it depends on.
func (r *runner) buildAll(overlay string, pkgs []mutant.PkgInfo) ([]*binary, error) {
	var bins []*binary
	for _, p := range pkgs {
		if p.HasTests {
			bins = append(bins, &binary{idx: len(bins), pkg: p})
		}
	}
	if err := os.MkdirAll(filepath.Join(r.work, "bin"), 0o755); err != nil {
		return nil, err
	}
	var g errgroup.Group
	g.SetLimit(max(1, r.cfg.Workers/2))
	for _, b := range bins {
		g.Go(func() error {
			out := filepath.Join(r.work, "bin", fmt.Sprintf("%03d.test%s", b.idx, exeSuffix))
			if err := r.goTestC(overlay, out, b.pkg.Path); err != nil {
				return err
			}
			if _, err := os.Stat(out); err == nil {
				b.path = out
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	built := bins[:0]
	for _, b := range bins {
		if b.path != "" {
			built = append(built, b)
		}
	}
	return built, nil
}

func (r *runner) goTestC(overlay, out, pkgPath string) error {
	cmd := exec.CommandContext(r.ctx, "go", "test", "-c", "-vet=off", "-overlay="+overlay, "-o", out, pkgPath)
	ownProcessGroup(cmd)
	cmd.WaitDelay = time.Second
	cmd.Dir = r.cfg.Dir
	// A stopped go command leaves its temporary directory behind, so that
	// goes into the work directory.
	cmd.Env = append(cmd.Environ(), "GOTMPDIR="+r.work) // Environ sets PWD to cmd.Dir
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go test -c %s: %v\n%s", pkgPath, err, output)
	}
	return nil
}

// recordTimeout applies to each test without a mutant.
const recordTimeout = 10 * time.Minute

// record runs every test once on its own with recording enabled. That costs
// one run per test, not per test and mutant, and yields the per-test
// coverage that `go test -cover` cannot provide, plus the MC/DC vectors of
// all passing tests. Failing tests are returned with the reason.
func (r *runner) record(bins []*binary) (map[int][]testRef, map[int][]mutant.Vector, int, map[string]string, error) {
	type job struct {
		bin  *binary
		name string
		file string
	}
	var jobs []job
	for _, b := range bins {
		names, err := listTests(r.ctx, b)
		if err != nil {
			return nil, nil, 0, nil, err
		}
		for _, n := range names {
			jobs = append(jobs, job{b, n, filepath.Join(r.work, "rec", fmt.Sprintf("%03d-%05d", b.idx, len(jobs)))})
		}
	}
	if err := os.MkdirAll(filepath.Join(r.work, "rec"), 0o755); err != nil {
		return nil, nil, 0, nil, err
	}

	cov := map[int][]testRef{}
	vecSet := map[int]map[mutant.Vector]bool{}
	failures := map[string]string{}
	var mu sync.Mutex
	var g errgroup.Group
	g.SetLimit(r.cfg.Workers)
	limit := min(max(1<<30, r.budget/int64(r.cfg.Workers)), r.budget)
	prog := startProgress(r.cfg.Progress, "tests recorded", len(jobs))
	defer prog.finish()
	for _, j := range jobs {
		g.Go(func() error {
			run := r.runLimited(j.bin, []string{j.name}, []string{"MUTONCE_RECORD=" + j.file}, recordTimeout, limit)
			prog.done.Add(1)
			rec, err := readRecord(j.file)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				return err
			}
			if !run.passed {
				failures[j.bin.pkg.Path+"."+j.name] = run.failure()
				return nil // a failing test cannot kill anything
			}
			for _, id := range rec.ids {
				cov[id] = append(cov[id], testRef{j.bin, j.name, run.dur, run.maxRSS})
			}
			for d, vs := range rec.vectors {
				if vecSet[d] == nil {
					vecSet[d] = map[mutant.Vector]bool{}
				}
				for _, v := range vs {
					vecSet[d][v] = true
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, 0, nil, err
	}
	vecs := map[int][]mutant.Vector{}
	for d, set := range vecSet {
		vs := slices.Collect(maps.Keys(set))
		// Map order is random; a stable order keeps suggestions stable.
		slices.SortFunc(vs, func(a, b mutant.Vector) int {
			return cmp.Or(cmp.Compare(a.Eval, b.Eval), cmp.Compare(a.Val, b.Val), cmpBool(a.Out, b.Out))
		})
		vecs[d] = vs
	}
	for _, refs := range cov {
		sort.Slice(refs, func(i, k int) bool {
			if refs[i].bin.idx != refs[k].bin.idx {
				return refs[i].bin.idx < refs[k].bin.idx
			}
			return refs[i].name < refs[k].name
		})
	}
	return cov, vecs, len(jobs), failures, nil
}

func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

var testName = regexp.MustCompile(`^(Test|Example|Fuzz)\w*$`)

func listTests(ctx context.Context, b *binary) ([]string, error) {
	cmd := exec.CommandContext(ctx, b.path, "-test.list", ".")
	cmd.Dir = b.pkg.Dir
	cmd.Env = cleanEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing tests of %s: %v", b.pkg.Path, err)
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); testName.MatchString(line) {
			names = append(names, line)
		}
	}
	return names, nil
}

// record is what one test run wrote to MUTONCE_RECORD: the mutation points
// it reached, one ID per line, and the MC/DC vectors as "d <id> <vector>
// <outcome>".
type record struct {
	ids     []int
	vectors map[int][]mutant.Vector
}

func readRecord(path string) (record, error) {
	rec := record{vectors: map[int][]mutant.Vector{}}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return rec, nil
	}
	if err != nil {
		return rec, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if f := strings.Fields(line); len(f) == 4 && f[0] == "d" {
			d, err1 := strconv.Atoi(f[1])
			v, err2 := strconv.ParseUint(f[2], 10, 64)
			out, err3 := strconv.ParseBool(f[3])
			if err1 == nil && err2 == nil && err3 == nil {
				rec.vectors[d] = append(rec.vectors[d], mutant.ParseVector(v, out))
			}
			continue
		}
		if id, err := strconv.Atoi(line); err == nil {
			rec.ids = append(rec.ids, id)
		}
	}
	return rec, sc.Err()
}

// sample picks n evenly spaced mutants so that schema and naive mode run the
// same subset.
func sample(ms []mutant.Mutant, n int) []mutant.Mutant {
	if n <= 0 || n >= len(ms) {
		return ms
	}
	out := make([]mutant.Mutant, n)
	for i := range n {
		out[i] = ms[i*len(ms)/n]
	}
	return out
}

type group struct {
	bin   *binary
	names []string
	dur   time.Duration
	mem   int64 // largest peak RSS of the tests
}

func groupByBinary(refs []testRef) []group {
	var gs []group
	for _, ref := range refs {
		if len(gs) == 0 || gs[len(gs)-1].bin != ref.bin {
			gs = append(gs, group{bin: ref.bin})
		}
		g := &gs[len(gs)-1]
		g.names = append(g.names, ref.name)
		g.dur += ref.dur
		g.mem = max(g.mem, ref.mem)
	}
	return gs
}

func (r *runner) timeout(g group) time.Duration {
	return time.Duration(r.cfg.TimeoutFactor*float64(g.dur)) + 2*time.Second
}

// memLimit is the memory counterpart of the timeout.
func (r *runner) memLimit(g group) int64 {
	return min(max(minMemLimit, int64(r.cfg.MemFactor*float64(g.mem))), r.budget)
}

// runLimited reserves the memory limit from the shared budget while the
// tests run, but not while the sandbox is restored. The run gets a temporary
// directory of its own: a process that is stopped, or that a mutant makes
// panic, leaves its files behind, which over thousands of mutants fills the
// disk, or the memory where /tmp is a tmpfs. It is not in the work directory
// and has a short name, because tests put Unix sockets there, whose path is
// limited to about 100 bytes.
func (r *runner) runLimited(b *binary, names, env []string, timeout time.Duration, limit int64) testRun {
	run := func(dir string) testRun {
		if err := r.mem.Acquire(r.ctx, limit); err != nil {
			return testRun{err: err}
		}
		defer r.mem.Release(limit)
		tmp, err := os.MkdirTemp("", "mut")
		if err != nil {
			return testRun{err: err}
		}
		defer removeAll(tmp)
		env := append(slices.Clip(env), "TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp)
		return runTests(r.ctx, b, dir, names, env, timeout, limit)
	}
	if r.boxes == nil {
		return run(b.pkg.Dir)
	}
	return r.boxes.run(b.pkg.Dir, run)
}

// exec runs a mutant and, with Recheck, a second time: a mutant whose
// verdict changes depends on chance, not on the tests' strength.
func (r *runner) exec(m mutant.Mutant, refs []testRef) Outcome {
	run := r.execSchema
	if r.cfg.Mode == "naive" {
		run = r.execNaive
	}
	first := run(m, refs)
	if !r.cfg.Recheck || first.Status == Error {
		return first
	}
	second := run(m, refs)
	detected := func(s Status) bool { return s == Killed || s == Timeout || s == Memory }
	if second.Status != Error && detected(first.Status) != detected(second.Status) {
		first.Detail = fmt.Sprintf("1st run: %s, 2nd run: %s", first.Status, second.Status)
		first.Status = Flaky
	}
	first.Duration += second.Duration
	return first
}

// execSchema runs only the tests that reach the mutant, in the binaries
// built once, with the mutant switched on by an environment variable.
func (r *runner) execSchema(m mutant.Mutant, refs []testRef) Outcome {
	start := time.Now()
	out := Outcome{Mutant: m, Tests: len(refs)}
	env := []string{"MUTONCE_ACTIVE=" + strconv.Itoa(m.ID)}
	for _, g := range r.order(m, refs) {
		run := r.runLimited(g.bin, g.names, env, r.timeout(g), r.memLimit(g))
		if classify(&out, g, run) {
			if out.Status == Killed {
				r.rememberKiller(m, g, run.output)
			}
			break
		}
	}
	if out.Status == "" {
		out.Status = Survived
	}
	out.Duration = time.Since(start)
	return out
}

type testKey struct {
	bin  int
	name string
}

// order puts the test that last killed a mutant of the same function in a
// run of its own before the others. Neighbouring mutants tend to fall to the
// same test, and a go test binary runs tests in source order no matter how
// -test.run lists them, so only a separate run can move it to the front.
func (r *runner) order(m mutant.Mutant, refs []testRef) []group {
	r.killersMu.Lock()
	k, ok := r.killers[m.File+"\x00"+m.Func]
	r.killersMu.Unlock()
	if ok && len(refs) > 1 && r.cfg.Reorder {
		for i, ref := range refs {
			if ref.bin.idx == k.bin && ref.name == k.name {
				rest := append(slices.Clone(refs[:i]), refs[i+1:]...)
				first := group{bin: ref.bin, names: []string{ref.name}, dur: ref.dur, mem: ref.mem}
				return append([]group{first}, groupByBinary(rest)...)
			}
		}
	}
	return groupByBinary(refs)
}

func (r *runner) rememberKiller(m mutant.Mutant, g group, output []byte) {
	name, _, _ := strings.Cut(killer(output), "/") // top-level test of a subtest
	if !slices.Contains(g.names, name) {
		return
	}
	r.killersMu.Lock()
	r.killers[m.File+"\x00"+m.Func] = testKey{g.bin.idx, name}
	r.killersMu.Unlock()
}

// execNaive is the conventional approach for comparison: a separate build
// per mutant. The mutant is hard-coded as a constant, so the compiler drops
// all other variants; test selection is the same as in schema mode.
func (r *runner) execNaive(m mutant.Mutant, refs []testRef) Outcome {
	start := time.Now()
	out := Outcome{Mutant: m, Tests: len(refs)}
	fail := func(err error) Outcome {
		out.Status, out.Detail = Error, err.Error()
		out.Duration = time.Since(start)
		return out
	}

	dir := filepath.Join(r.work, "naive", strconv.Itoa(m.ID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fail(err)
	}
	defer os.RemoveAll(dir)
	host := r.res.Runtime[m.Pkg]
	hostFile := filepath.Join(dir, filepath.Base(host))
	if err := os.WriteFile(hostFile, mutant.WithActive(r.res.Overlay[host], m.ID), 0o644); err != nil {
		return fail(err)
	}
	replace := maps.Clone(r.replace)
	replace[host] = hostFile
	overlay, err := writeOverlayJSON(filepath.Join(dir, "overlay.json"), replace)
	if err != nil {
		return fail(err)
	}

	for _, g := range groupByBinary(refs) {
		bin := &binary{idx: g.bin.idx, pkg: g.bin.pkg, path: filepath.Join(dir, fmt.Sprintf("%03d.test%s", g.bin.idx, exeSuffix))}
		if err := r.goTestC(overlay, bin.path, bin.pkg.Path); err != nil {
			return fail(err)
		}
		g.bin = bin
		if classify(&out, g, r.runLimited(bin, g.names, nil, r.timeout(g), r.memLimit(g))) {
			break
		}
	}
	if out.Status == "" {
		out.Status = Survived
	}
	out.Duration = time.Since(start)
	return out
}

// classify records a decisive test run and reports whether it was one.
func classify(out *Outcome, g group, run testRun) bool {
	switch {
	case run.err != nil:
		out.Status, out.Detail = Error, run.err.Error()
	case run.timedOut:
		out.Status, out.KilledBy = Timeout, g.bin.pkg.Path
		if run.maxRSS > 0 {
			// Tells a hang from a runaway that was still growing.
			out.Detail = fmt.Sprintf("peak memory %d MiB of a %d MiB limit", run.maxRSS>>20, run.limit>>20)
		}
	case run.oom:
		out.Status, out.KilledBy, out.Detail = Memory, g.bin.pkg.Path, run.exit
	case !run.passed:
		k := killer(run.output)
		out.Status, out.KilledBy = Killed, g.bin.pkg.Path+"."+k
		if k == "(exit)" {
			out.Detail = run.exit // no failing test and no crash message
		}
	default:
		return false
	}
	return true
}

var failLine = regexp.MustCompile(`--- FAIL: (\S+)`)

func killer(output []byte) string {
	if m := failLine.FindSubmatch(output); m != nil {
		return string(m[1])
	}
	for _, s := range []string{"fatal error", "panic"} {
		if bytes.Contains(output, []byte(s+":")) {
			return "(" + s + ")"
		}
	}
	if signalCrash.Match(output) {
		return "(signal)"
	}
	return "(exit)"
}

// signalCrash matches the runtime's report of a fatal signal outside Go
// code, e.g. "SIGSEGV: segmentation violation".
var signalCrash = regexp.MustCompile(`(?m)^SIG[A-Z]+: `)

// runtimeFault reports whether the process died from a fatal signal inside
// the Go runtime itself, without a failing test. The runtime does not always
// fail cleanly when its memory limit is reached: Go 1.27's garbage collector
// can crash with SIGSEGV instead of reporting "out of memory". A mutant
// cannot otherwise make the runtime fault (short of unsafe code), so this
// counts as exceeding the memory limit.
func runtimeFault(exitCode int, output []byte) bool {
	if exitCode != 2 || failLine.Match(output) {
		return false
	}
	loc := signalCrash.FindIndex(output)
	if loc == nil {
		return false
	}
	// The first frame follows the first goroutine header after the signal.
	rest := output[loc[1]:]
	i := bytes.Index(rest, []byte("\ngoroutine "))
	if i < 0 {
		return false
	}
	rest = rest[i+1:]
	j := bytes.IndexByte(rest, '\n')
	return j >= 0 && bytes.HasPrefix(rest[j+1:], []byte("runtime."))
}

type testRun struct {
	passed   bool
	timedOut bool
	oom      bool
	dur      time.Duration
	maxRSS   int64
	limit    int64 // memory limit of the run
	output   []byte
	exit     string // how a failed process ended, e.g. "exit status 2"
	err      error
}

// failure describes in one line why a run without a mutant failed.
func (run testRun) failure() string {
	switch {
	case run.err != nil:
		return firstLine(run.err.Error())
	case run.timedOut:
		return fmt.Sprintf("still running after %s", recordTimeout)
	case run.oom:
		return fmt.Sprintf("exceeded the memory limit of %d MiB (see -mem-budget)", run.limit>>20)
	}
	if m := failMessage.FindSubmatch(run.output); m != nil {
		return strings.TrimSpace(string(m[1]) + string(m[2])) // one of them is empty
	}
	return run.exit
}

// failMessage matches what a failing test logged first, or else a panic.
var failMessage = regexp.MustCompile(`(?m)(?:^\s*--- FAIL: .*\n)+(\s+\S.*)|^((?:panic|fatal error): .*)`)

// runTests runs the named top-level tests of a binary under a procGuard, so
// mutants that loop, deadlock or allocate without bound are stopped together
// with any child processes.
func runTests(ctx context.Context, b *binary, dir string, names []string, env []string, timeout time.Duration, memLimit int64) testRun {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = regexp.QuoteMeta(n)
	}
	cmd := exec.CommandContext(ctx, b.path, "-test.run", "^("+strings.Join(quoted, "|")+")$", "-test.failfast")
	cmd.Dir = dir
	cmd.Env = append(cleanEnv(), env...)
	guard := newGuard(cmd, memLimit)
	cmd.WaitDelay = time.Second
	out := &capped{limit: 64 << 10}
	cmd.Stdout, cmd.Stderr = out, out

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return testRun{err: err}
	}
	if err := guard.started(cmd); err != nil {
		_ = cmd.Cancel()
		_ = cmd.Wait()
		guard.finished(cmd)
		return testRun{err: err}
	}
	err := cmd.Wait()
	run := testRun{dur: time.Since(start), output: out.bytes(), limit: memLimit}
	var exceeded bool
	run.maxRSS, exceeded = guard.finished(cmd)
	settle(&run, ctx.Err() == context.DeadlineExceeded, exceeded, err)
	return run
}

// settle sets the verdict of a finished test process. Reaching the memory
// limit comes first: a process may hang after crashing at the limit until
// the timeout ends it.
func settle(run *testRun, timedOut, exceeded bool, err error) {
	var exit *exec.ExitError
	switch {
	case exceeded:
		run.oom = true
		if timedOut {
			run.exit = "reached its memory limit and did not exit until the timeout"
		}
	case timedOut:
		run.timedOut = true
	case err == nil:
		run.passed = true
	case !errors.As(err, &exit):
		run.err = err
	case outOfMemory.Match(run.output), killedByOS(exit):
		run.oom = true
	case runtimeFault(exit.ExitCode(), run.output):
		run.oom = true
		run.exit = "the Go runtime crashed, most likely out of memory"
	default:
		run.exit = exit.Error()
	}
}

// outOfMemory matches the runtime's messages, e.g. "fatal error: runtime: out
// of memory" or "fatal error: out of memory allocating heap arena metadata".
var outOfMemory = regexp.MustCompile(`fatal error: [^\n]*out of memory|cannot allocate memory`)

// listPackages lists the packages matched by patterns, for choosing the
// tests independently of the mutated packages.
func listPackages(dir string, patterns []string) ([]mutant.PkgInfo, error) {
	args := append([]string{"list", "-f", "{{.ImportPath}}\t{{.Name}}\t{{.Dir}}\t{{len .TestGoFiles}}\t{{len .XTestGoFiles}}"}, patterns...)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list %s: %v: %s", strings.Join(patterns, " "), err, strings.TrimSpace(stderr.String()))
	}
	var pkgs []mutant.PkgInfo
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 5 {
			continue
		}
		pkgs = append(pkgs, mutant.PkgInfo{Path: f[0], Name: f[1], Dir: f[2], HasTests: f[3] != "0" || f[4] != "0"})
	}
	return pkgs, nil
}

// moduleRoot is the directory of the go.mod that governs dir.
func moduleRoot(dir string) (string, error) {
	cmd := exec.Command("go", "env", "GOMOD")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go env GOMOD: %w", err)
	}
	gomod := strings.TrimSpace(string(out))
	if gomod == "" || gomod == os.DevNull {
		return "", fmt.Errorf("%s is not inside a Go module", dir)
	}
	return filepath.Dir(gomod), nil
}

// removeAll is os.RemoveAll that also removes what a test left in
// directories without write permission.
func removeAll(dir string) {
	if os.RemoveAll(dir) == nil {
		return
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}

func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "MUTONCE_") {
			env = append(env, kv)
		}
	}
	return env
}

// capped keeps the first bytes of the output, since a mutant may print
// forever, plus the last few, where the runtime reports fatal errors.
type capped struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	tail  []byte
	limit int
}

const tailSize = 4 << 10

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := c.limit - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(len(p), room)])
	}
	c.tail = append(c.tail, p[max(0, len(p)-tailSize):]...)
	if len(c.tail) > tailSize {
		c.tail = append(c.tail[:0], c.tail[len(c.tail)-tailSize:]...)
	}
	return len(p), nil
}

func (c *capped) bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.buf.Len() < c.limit {
		return c.buf.Bytes()
	}
	return append(append(c.buf.Bytes(), "\n…\n"...), c.tail...)
}
