# Changelog

## Unreleased

### Fixed

- Windows: a mutant that reached its memory limit and then hung in its
  exit until the timeout was reported as TIMEOUT; it is MEMORY now, as the
  job's peak memory shows the limit was reached.
- Ctrl-C and SIGTERM left the work directory in the temporary directory and,
  on Unix, the running test processes alive, without their timeout. mutonce
  now stops them, removes the directory and exits with status 1; a second
  signal ends it at once.
- Test processes that were stopped or crashed left their temporary files
  behind, gigabytes over a long run. Every process now has a temporary
  directory of its own in the work directory (`TMPDIR`; `TMP` and `TEMP` on
  Windows), which is removed after it.

### Added

- A mutant that times out reports its peak memory against the limit, which
  tells a hang from a runaway that was still growing.
- `-shard 1/4` runs one of several equal parts of the mutants, so that a run
  can be spread over parallel CI jobs. The JSON report names the part.

## v0.3.0 (2026-12-20)

### Changed

- **`-mcdc` measures decisions with a single condition.** Besides `&&`/`||`
  expressions, it now counts every `if` and `for` condition, every case of a
  `switch` (as `tag == x` when the switch has a tag), every type of a type
  switch case, every comparison and every `!` expression, wherever they
  appear. These are the places gobco counts as conditions, so `-mcdc` can
  replace it as a condition coverage gate. For a single condition, MC/DC means
  that it was seen true and false.

  This is the new default of `-mcdc` rather than a separate flag: Go's own
  coverage tool measures statements, not branches, so without single
  conditions a gate on `-mcdc` cannot tell whether `if err != nil` was ever
  true, and mutonce is young enough to change the meaning of its numbers once.
  Decision and condition counts are therefore not comparable with v0.2.0, and
  existing `-mcdc-min` gates will usually report lower percentages.
- Single conditions get a plain call as probe instead of a closure, so they
  are measured even when they call `recover` or have a named bool type.
- Recorded vectors of single conditions are deduplicated with an atomic flag,
  which keeps conditions in hot loops cheap during the coverage run.
- The report lists a decision with a single condition on one line, with the
  value that was seen.

### Added

- `-mcdc-per-package` applies `-mcdc-min` to every package instead of the
  total and names each package below the threshold.
- `.golangci.yml`: golangci-lint passes with errcheck exemptions for report
  output and cleanup.

## v0.2.0 (2026-11-25)

- Fix exponential growth of the schema for long `&&`/`||` and arithmetic
  chains; memory verdicts aware of cgroup limits and OOM kills.
- Report decisions that cannot be measured, with the reason; `mcdcTotal` and
  `mcdcPackages` in the JSON report; `-mcdc-min` gate with exit code 3.

## v0.1.0 (2026-11-25)

- First release: mutant schemata, per-test coverage, sandboxes, memory
  guards, diff mode, MC/DC for `&&`/`||` decisions.
