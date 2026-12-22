package run

import (
	"strings"
	"testing"
	"time"
)

func TestProgress(t *testing.T) {
	p := &progress{what: "mutants run", total: 400}
	if got := p.line(12 * time.Second); got != "0 of 400 mutants run, 12s elapsed" {
		t.Error(got)
	}
	p.done.Store(100)
	p.survived.Store(7)
	if got := p.line(time.Minute); got != "100 of 400 mutants run, 7 survived, 1m0s elapsed, about 3m0s left" {
		t.Error(got)
	}
	p.done.Store(400)
	if got := p.line(4 * time.Minute); got != "400 of 400 mutants run, 7 survived, 4m0s elapsed" {
		t.Error(got)
	}

	// Lines appear even while nothing finishes, and none after finish.
	defer func(d time.Duration) { progressEvery = d }(progressEvery)
	progressEvery = time.Millisecond
	var out strings.Builder
	p = startProgress(&out, "tests recorded", 3)
	time.Sleep(50 * time.Millisecond)
	p.finish()
	if n := out.Len(); !strings.HasPrefix(out.String(), "0 of 3 tests recorded, ") {
		t.Errorf("%d bytes: %q", n, out.String())
	}
}
