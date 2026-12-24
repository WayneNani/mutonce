package run

import (
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// progressEvery is the interval of the progress lines; shorter steps stay
// silent.
var progressEvery = 10 * time.Second

// progress reports on a long step at regular intervals, also while nothing
// finishes.
type progress struct {
	what           string // e.g. "mutants run"
	total          int
	done, survived atomic.Int64
	start          time.Time
	stop, stopped  chan struct{}
}

func startProgress(w io.Writer, what string, total int) *progress {
	p := &progress{what: what, total: total, start: time.Now(), stop: make(chan struct{}), stopped: make(chan struct{})}
	tick := time.NewTicker(progressEvery)
	go func() {
		defer close(p.stopped)
		defer tick.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-tick.C:
				fmt.Fprintln(w, p.line(time.Since(p.start)))
			}
		}
	}()
	return p
}

// finish returns once no more lines are written.
func (p *progress) finish() {
	close(p.stop)
	<-p.stopped
}

func (p *progress) line(elapsed time.Duration) string {
	done := int(p.done.Load())
	s := fmt.Sprintf("%d of %d %s", done, p.total, p.what)
	if n := p.survived.Load(); n > 0 {
		s += fmt.Sprintf(", %d survived", n)
	}
	s += fmt.Sprintf(", %s elapsed", elapsed.Round(time.Second))
	if done > 0 && done < p.total {
		left := elapsed / time.Duration(done) * time.Duration(p.total-done)
		s += fmt.Sprintf(", about %s left", left.Round(time.Second))
	}
	return s
}
