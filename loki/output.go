package loki

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/thalesfsp/sypl/v2/formatter"
	"github.com/thalesfsp/sypl/v2/level"
	"github.com/thalesfsp/sypl/v2/message"
	"github.com/thalesfsp/sypl/v2/output"
)

//////
// Consts, vars, and types.
//////

// outputName is the output's name.
const outputName = "Loki"

// closeGrace is how long Close waits, after aborting, for the drain to end.
const closeGrace = 100 * time.Millisecond

// lokiOutput is the outer, user-facing output: an `output.Async` wrapper
// (drop-oldest) around `innerOutput`, adding delivery-waiting Flush.
type lokiOutput struct {
	*output.Proxy

	async  output.IOutput
	client *client
	set    *settings

	closeOnce sync.Once
	closeErr  error
}

// Flush drains the async buffer, then waits - up to the flush timeout -
// until every buffered line was delivered, or dropped. It returns
// `ErrFlushTimeout` when the deadline passes first.
func (o *lokiOutput) Flush() error {
	var errs []error

	if f, ok := o.async.(interface{ Flush() error }); ok {
		errs = append(errs, f.Flush())
	}

	errs = append(errs, o.client.flush(o.set.flushTimeout))

	return errors.Join(errs...)
}

// Close drains the async buffer, flushes - up to the close timeout - and
// stops the sender, dropping (and reporting) whatever wasn't delivered.
// It's idempotent.
//
// The whole call is bounded by the close timeout (plus a short grace): if
// draining the async buffer, and delivering, takes longer, the sender is
// aborted - the rest is dropped, and reported - and `ErrFlushTimeout` is
// returned while the drain finishes in the background.
func (o *lokiOutput) Close() error {
	o.closeOnce.Do(func() {
		done := make(chan error, 1)

		go func() {
			if c, ok := o.async.(io.Closer); ok {
				done <- c.Close()

				return
			}

			done <- o.client.close(o.set.closeTimeout)
		}()

		timer := time.NewTimer(o.set.closeTimeout)
		defer timer.Stop()

		select {
		case o.closeErr = <-done:
			return
		case <-timer.C:
		}

		o.client.abort()

		grace := time.NewTimer(closeGrace)
		defer grace.Stop()

		select {
		case err := <-done:
			o.closeErr = errors.Join(ErrFlushTimeout, err)
		case <-grace.C:
			o.closeErr = ErrFlushTimeout
		}
	})

	return o.closeErr
}

// innerOutput is the formatting output the async worker writes to. Its
// Flush only seals the current batch (the async interval flusher calls it,
// so it must never wait); its Close is the bounded client close.
type innerOutput struct {
	*output.Proxy

	client *client
	set    *settings
}

// Write hands the message's own level to the client - which only sees the
// formatted bytes - then writes it. Only the async worker goroutine calls
// it, one message at a time, so the hand-over can't interleave.
func (o *innerOutput) Write(m message.IMessage) error {
	o.client.setNextLevel(strings.ToLower(m.GetLevel().String()))

	defer o.client.setNextLevel("")

	return o.Proxy.Write(m)
}

// Flush seals the current batch without waiting for its delivery.
func (o *innerOutput) Flush() error {
	o.client.seal()

	return nil
}

// Close flushes - up to the close timeout - and stops the sender.
func (o *innerOutput) Close() error {
	return o.client.close(o.set.closeTimeout)
}

//////
// Factory.
//////

// Output is a built-in `output` - named "Loki" - that ships each line to a
// Loki push endpoint (`POST <cfg.URL>/loki/api/v1/push`), JSON-formatted
// by default.
//
// Lines are batched - sent at 1 MiB (uncompressed), 1000 lines, or 1 s
// after the batch's first line, whichever first (see the `WithBatch*`
// options) - and posted gzip-compressed by a background goroutine, so
// logging never waits on the network. 5xx, timeouts and connection errors
// are retried (3 attempts in total); 429 and other 4xx drop the batch at
// once. Every drop is counted, and reported through `WithOnDrop`, and
// `WithOnError` (default: one rate-limited line on stderr).
//
// It never stops the application: construction does no network I/O, and
// an invalid config (missing URL or Service) is reported - every line is
// then dropped - instead of returned, panicked, or exited on.
//
// Capabilities: `Flush() error` (waits for delivery, bounded by
// `WithFlushTimeout`), and idempotent `Close() error` (bounded by
// `WithCloseTimeout`) - both reached by `sypl.Flush`, and `sypl.Close`.
func Output(
	cfg Config,
	maxLevel level.Level,
	opts ...Option,
) output.IOutput {
	return newOutput(cfg, maxLevel, newSettings(opts...))
}

// newOutput builds the output from resolved settings.
func newOutput(
	cfg Config,
	maxLevel level.Level,
	set *settings,
) *lokiOutput {
	rep := newReporter(set)

	c := newClient(cfg, set, rep)

	formatting := output.New(outputName, maxLevel, c).SetFormatter(formatter.JSON())

	inner := &innerOutput{client: c, set: set}

	inner.Proxy = output.NewProxy(formatting, inner)

	async := output.Async(
		inner,
		output.AsyncWithPolicy(output.AsyncPolicyDropOldest),
		output.AsyncWithBufferSize(set.bufferSize),
		output.AsyncWithFlushInterval(set.batchMaxWait),
		output.AsyncWithErrorHandler(func(err error) {
			if errors.Is(err, output.ErrAsyncDropped) {
				rep.drop(1, err)

				return
			}

			rep.error(err)
		}),
	)

	o := &lokiOutput{async: async, client: c, set: set}

	o.Proxy = output.NewProxy(async, o)

	return o
}

// newTLSConfig returns a TLS config trusting `roots`.
func newTLSConfig(roots *x509.CertPool) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
}
