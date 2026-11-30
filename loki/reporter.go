package loki

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// reporter delivers drops and failures to the user callbacks, or - by
// default - to stderr, rate-limited to one line per `every`. It never
// panics, and never exits.
type reporter struct {
	onDrop  func(n int)
	onError func(err error)
	every   time.Duration
	stderr  io.Writer

	dropped atomic.Uint64

	mu         sync.Mutex
	last       time.Time
	suppressed int
}

// newReporter is the reporter factory.
func newReporter(s *settings) *reporter {
	return &reporter{
		onDrop:  s.onDrop,
		onError: s.onError,
		every:   s.reportEvery,
		stderr:  s.stderr,
	}
}

// drop counts `n` dropped lines, and reports them with `reason`.
func (r *reporter) drop(n int, reason error) {
	if n <= 0 {
		return
	}

	total := r.dropped.Add(uint64(n))

	if r.onDrop != nil {
		r.onDrop(n)
	}

	r.error(fmt.Errorf("%w: %d line(s) (total: %d): %w", ErrDropped, n, total, reason))
}

// error reports `err` to the error callback, or to stderr (rate-limited).
func (r *reporter) error(err error) {
	if err == nil {
		return
	}

	if r.onError != nil {
		r.onError(err)

		return
	}

	r.mu.Lock()

	now := time.Now()

	if !r.last.IsZero() && now.Sub(r.last) < r.every {
		r.suppressed++

		r.mu.Unlock()

		return
	}

	suppressed := r.suppressed

	r.suppressed = 0
	r.last = now

	r.mu.Unlock()

	// Best effort: a broken stderr is not worth failing over.
	_, _ = fmt.Fprintf(r.stderr, "sypl/loki: %v (%d similar message(s) suppressed)\n", err, suppressed)
}
