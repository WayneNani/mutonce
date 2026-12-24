// Command mutonce is mutation testing for Go with mutant schemata: all
// mutants are compiled into the code once, behind runtime switches, and each
// mutant only costs a process start of an already built test binary plus the
// tests that actually reach it.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/WayneNani/mutonce/internal/mutant"
	"github.com/WayneNani/mutonce/internal/run"
)

func main() {
	dir := flag.String("C", ".", "directory of the Go module to test")
	mode := flag.String("mode", "schema", "schema, or naive (for comparison: one build per mutant)")
	ops := flag.String("ops", "all", "operators, comma-separated: ROR,LCR,AOR,SBR,RET,ERR,SEL; none for MC/DC alone")
	mcdc := flag.Bool("mcdc", false, "also measure MC/DC coverage of the mutated packages")
	mcdcMin := flag.Float64("mcdc-min", 0, "exit with code 3 if MC/DC is below this percentage; implies -mcdc")
	perPkg := flag.Bool("mcdc-per-package", false, "apply -mcdc-min to every package instead of the total")
	workers := flag.Int("j", runtime.NumCPU(), "parallel test processes")
	factor := flag.Float64("timeout-factor", 5, "timeout = factor × runtime of the tests without mutation + 2s")
	recheck := flag.Bool("recheck", false, "run every mutant twice and mark changing verdicts as flaky")
	reorder := flag.Bool("reorder", false, "run the test that last killed a mutant in the same function first")
	memFactor := flag.Float64("mem-factor", 4, "memory limit = factor × peak memory of the tests without mutation (at least 512 MiB)")
	memBudget := flag.String("mem-budget", "", "memory for all test processes together, e.g. 8G (default: half the available RAM)")
	limit := flag.Int("limit", 0, "run only an even sample of N covered mutants")
	shard := flag.String("shard", "", "run only this part of the mutants, e.g. 1/4: the parts 1/4 to 4/4 together are all")
	diff := flag.String("diff", "", "only mutate lines changed since this git ref, e.g. main or HEAD~1")
	tests := flag.String("tests", "", "packages whose tests run, comma-separated, e.g. ./... (default: the mutated packages)")
	baseline := flag.String("baseline", "", "exit with code 3 if a mutant is undetected that is not in this file")
	update := flag.Bool("update-baseline", false, "write the undetected mutants to the -baseline file instead of comparing with it")
	github := flag.Bool("github", false, "also print undetected mutants, with -baseline only new ones, as GitHub Actions annotations")
	jsonOut := flag.String("json", "", "also write the result as JSON to this file")
	keep := flag.Bool("keep", false, "keep the work directory with overlay and binaries")
	sandbox := flag.Bool("sandbox", true, "run tests in copies of the module so mutants leave no files in the project")
	verbose := flag.Bool("v", false, "show the steps, plus uncovered mutants and timeouts")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: mutonce [flags] [packages]   (default: ./...)\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	if *mode != "schema" && *mode != "naive" {
		fail(fmt.Errorf("unknown mode %q", *mode))
	}
	opSet, err := mutant.ParseOps(*ops)
	if err != nil {
		fail(err)
	}
	if *mcdcMin < 0 || *mcdcMin > 100 {
		fail(fmt.Errorf("-mcdc-min must be between 0 and 100"))
	}
	if *mcdcMin > 0 {
		*mcdc = true
	}
	if *perPkg && *mcdcMin == 0 {
		fail(fmt.Errorf("-mcdc-per-package needs -mcdc-min"))
	}
	if len(opSet) == 0 && !*mcdc {
		fail(fmt.Errorf("-ops none leaves nothing to do without -mcdc"))
	}
	if *update && *baseline == "" {
		fail(fmt.Errorf("-update-baseline needs -baseline"))
	}
	if *update && (*diff != "" || *limit > 0 || *shard != "") {
		fail(fmt.Errorf("-update-baseline needs all mutants, so it does not work with -diff, -limit or -shard"))
	}
	if *baseline != "" && len(opSet) == 0 {
		fail(fmt.Errorf("-baseline has nothing to compare with -ops none"))
	}
	var known run.Baseline
	if *baseline != "" && !*update {
		// Before the run, so that a wrong path does not cost one.
		if known, err = run.ReadBaseline(*baseline); err != nil {
			fail(fmt.Errorf("reading the baseline (-update-baseline creates one): %w", err))
		}
	}
	part, parts, err := parseShard(*shard)
	if err != nil {
		fail(err)
	}
	budget, err := parseSize(*memBudget)
	if err != nil {
		fail(err)
	}
	absDir, err := filepath.Abs(*dir)
	if err != nil {
		fail(err)
	}
	patterns := flag.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	cfg := run.Config{
		Dir:           absDir,
		Patterns:      patterns,
		Ops:           opSet,
		Mode:          *mode,
		Workers:       *workers,
		TimeoutFactor: *factor,
		MemFactor:     *memFactor,
		MemBudget:     budget,
		Limit:         *limit,
		Shard:         part,
		Shards:        parts,
		Diff:          *diff,
		TestPatterns:  splitList(*tests),
		Recheck:       *recheck,
		Reorder:       *reorder,
		MCDC:          *mcdc,
		NoSandbox:     !*sandbox,
		Keep:          *keep,
	}
	if *verbose {
		cfg.Log = os.Stderr
	}
	if info, err := os.Stderr.Stat(); *verbose || err == nil && info.Mode()&os.ModeCharDevice != 0 {
		cfg.Progress = os.Stderr
	}

	rep, err := run.Run(cfg)
	if err != nil {
		fail(err)
	}
	if known != nil {
		rep.CompareBaseline(*baseline, known)
	}
	rep.Print(os.Stdout, *verbose)
	if *github {
		rep.PrintGitHub(os.Stdout)
	}
	if *jsonOut != "" {
		if err := rep.WriteJSON(*jsonOut); err != nil {
			fail(err)
		}
	}
	if *update {
		if err := rep.WriteBaseline(*baseline); err != nil {
			fail(err)
		}
	}
	ok := *mcdcMin == 0 || mcdcGate(os.Stderr, rep, *mcdcMin, *perPkg)
	if b := rep.Gate; b != nil && len(b.New) > 0 {
		fmt.Fprintf(os.Stderr, "mutonce: %d undetected mutant(s) not in %s\n", len(b.New), b.File)
		ok = false
	}
	if !ok {
		os.Exit(3)
	}
}

// mcdcGate reports whether MC/DC reaches min percent, in total or with
// perPkg in every package, and names what falls short.
func mcdcGate(w io.Writer, rep *run.Report, min float64, perPkg bool) bool {
	if !perPkg {
		if rep.MCDCBelow(min) {
			fmt.Fprintf(w, "mutonce: MC/DC of %.1f %% is below the minimum of %g %%\n", rep.MCDCTotal.Percent, min)
			return false
		}
		return true
	}
	below := rep.MCDCPackagesBelow(min)
	for _, s := range below {
		fmt.Fprintf(w, "mutonce: MC/DC of %.1f %% in %s is below the minimum of %g %%\n", s.Percent, s.Pkg, min)
	}
	return len(below) == 0
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// parseShard parses "1/4", part 1 of 4; "" means everything.
func parseShard(s string) (part, parts int, err error) {
	if s == "" {
		return 0, 0, nil
	}
	a, b, _ := strings.Cut(s, "/")
	part, errPart := strconv.Atoi(a)
	parts, errParts := strconv.Atoi(b)
	if errPart != nil || errParts != nil || part < 1 || part > parts {
		return 0, 0, fmt.Errorf("invalid -shard %q (e.g. 1/4)", s)
	}
	return part, parts, nil
}

// parseSize parses sizes like 512M or 8G; "" means automatic.
func parseSize(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	shift := 0
	switch strings.ToUpper(s[len(s)-1:]) {
	case "K":
		shift = 10
	case "M":
		shift = 20
	case "G":
		shift = 30
	}
	if shift > 0 {
		s = s[:len(s)-1]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid size %q (e.g. 512M or 8G)", s)
	}
	return n << shift, nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "mutonce:", err)
	os.Exit(1)
}
