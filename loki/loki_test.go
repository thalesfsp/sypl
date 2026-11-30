package loki

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thalesfsp/sypl/v2"
	"github.com/thalesfsp/sypl/v2/fields"
	"github.com/thalesfsp/sypl/v2/formatter"
	"github.com/thalesfsp/sypl/v2/level"
)

// L1: gzip JSON push, labels exactly {service,host,level}, level matching
// the message level, line = the formatted JSON.
func TestL1_PushFormatLabelsAndLevel(t *testing.T) {
	srv := newFakeLoki(t, nil)

	l, o := newLogger(t, srv.URL, WithBatchMaxWait(time.Minute))

	if o.GetName() != "Loki" {
		t.Fatalf("name = %q, want Loki", o.GetName())
	}

	l.Infoln("hello info")
	l.Errorln("hello error")
	l.Debugln("hello debug")

	if err := l.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	reqs := srv.requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}

	r := reqs[0]

	if r.method != http.MethodPost || r.path != "/loki/api/v1/push" {
		t.Fatalf("got %s %s", r.method, r.path)
	}

	if r.header.Get("Content-Encoding") != "gzip" || r.header.Get("Content-Type") != "application/json" {
		t.Fatalf("headers = %v", r.header)
	}

	seen := map[string]bool{}

	for _, s := range r.payload.Streams {
		checkStream(t, s, map[string]string{
			strings.ToLower(level.Info.String()):  "hello info",
			strings.ToLower(level.Error.String()): "hello error",
			strings.ToLower(level.Debug.String()): "hello debug",
		})

		seen[s.Stream["level"]] = true
	}

	if len(seen) != 3 || len(r.payload.Streams) != 3 {
		t.Fatalf("levels seen = %v, streams = %d, want info/error/debug in 3 streams", seen, len(r.payload.Streams))
	}
}

// checkStream asserts a stream's labels are exactly {service,host,level},
// and each line is the formatted JSON carrying the stream's level.
func checkStream(t *testing.T, s pushStream, want map[string]string) {
	t.Helper()

	if len(s.Stream) != 3 || s.Stream["service"] != testService || s.Stream["host"] != "h1" {
		t.Fatalf("labels = %v, want exactly service=svc host=h1 level=...", s.Stream)
	}

	lvl := s.Stream["level"]

	for _, v := range s.Values {
		var line map[string]any
		if err := json.Unmarshal([]byte(v[1]), &line); err != nil {
			t.Fatalf("line is not JSON: %q", v[1])
		}

		if line["level"] != lvl {
			t.Fatalf("stream level %q, line level %v", lvl, line["level"])
		}

		if wantMsg, ok := want[lvl]; !ok || !strings.Contains(fmt.Sprint(line["message"]), wantMsg) {
			t.Fatalf("level %q carries %v, want %q", lvl, line["message"], wantMsg)
		}

		if line["component"] != "test" {
			t.Fatalf("component missing from the JSON line: %v", line)
		}

		if _, err := time.Parse(time.RFC3339, fmt.Sprint(line["timestamp"])); err != nil {
			t.Fatalf("timestamp: %v", err)
		}

		if len(v[0]) < 19 {
			t.Fatalf("timestamp %q is not unix nanoseconds", v[0])
		}
	}
}

// L1 (negative side): with no level handed over by the output, a non-JSON
// line gets level="unknown"; so does a level outside the known set.
func TestL1_UnknownLevel(t *testing.T) {
	c := &client{}

	if got := c.levelFor("plain text"); got != unknownLevel {
		t.Errorf("no hand-over, non-JSON: level = %q, want unknown", got)
	}

	c.setNextLevel("bogus")

	if got := c.levelFor(`{"level":"info"}`); got != unknownLevel {
		t.Errorf("bogus hand-over: level = %q, want unknown", got)
	}

	c.setNextLevel("")

	if got := c.levelFor(`{"level":"info"}`); got != "info" {
		t.Errorf("cleared hand-over: level = %q, want info", got)
	}
}

func TestLevelOf(t *testing.T) {
	info, errLvl := strings.ToLower(level.Info.String()), strings.ToLower(level.Error.String())

	cases := map[string]string{
		`{"level":"info","message":"x"}`:  info,
		`{"level":"ERROR"}`:               errLvl,
		`{"level":"trace"}`:               strings.ToLower(level.Trace.String()),
		`{"message":"no level"}`:          unknownLevel,
		`{"level":"made-up-high-cardin"}`: unknownLevel,
		`{"level":42}`:                    unknownLevel,
		`{"level":"info"`:                 unknownLevel,
		`level=info`:                      unknownLevel,
		``:                                unknownLevel,
	}

	for in, want := range cases {
		if got := levelOf(in); got != want {
			t.Errorf("levelOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// L2: 1000 lines -> one request (count trigger).
func TestL2_CountTrigger(t *testing.T) {
	srv := newFakeLoki(t, nil)

	l, _ := newLogger(t, srv.URL, WithBatchMaxWait(time.Minute))

	for i := range 1000 {
		l.Infoln("line", i)
	}

	eventually(t, 5*time.Second, "the 1000-line batch", func() bool { return len(srv.requests()) == 1 })

	// No other request follows: the trigger sent exactly one full batch.
	time.Sleep(100 * time.Millisecond)

	reqs := srv.requests()
	if len(reqs) != 1 || len(reqs[0].lines()) != 1000 {
		t.Fatalf("requests = %d, lines in first = %d, want 1 x 1000", len(reqs), len(reqs[0].lines()))
	}
}

// L2: 1 MiB of line bytes -> a send (size trigger), never over the cap.
func TestL2_SizeTrigger(t *testing.T) {
	srv := newFakeLoki(t, nil)

	l, _ := newLogger(t, srv.URL, WithBatchMaxWait(time.Minute))

	payload := strings.Repeat("x", 10*1024)

	for range 110 {
		l.Infoln(payload)
	}

	eventually(t, 5*time.Second, "a size-triggered batch", func() bool { return len(srv.requests()) >= 1 })

	first := srv.requests()[0]

	total := 0
	for _, line := range first.lines() {
		total += len(line)
	}

	if total > DefaultBatchMaxBytes || total < DefaultBatchMaxBytes-12*1024 {
		t.Fatalf("batch bytes = %d, want just under %d", total, DefaultBatchMaxBytes)
	}

	if n := len(first.lines()); n >= 110 {
		t.Fatalf("batch lines = %d: the size trigger never fired", n)
	}
}

// L2: one line arrives ~1 s after being logged (time trigger), default
// wait.
func TestL2_TimeTrigger(t *testing.T) {
	srv := newFakeLoki(t, nil)

	l, _ := newLogger(t, srv.URL)

	start := time.Now()

	l.Infoln("lonely line")

	eventually(t, 2*time.Second, "the time-triggered batch", func() bool { return len(srv.requests()) == 1 })

	if elapsed := time.Since(start); elapsed > DefaultBatchMaxWait+500*time.Millisecond {
		t.Fatalf("arrived after %s, want within ~1s", elapsed)
	}
}

// L3: a hung server never blocks logging; drops are counted.
func TestL3_HungServerNeverBlocks(t *testing.T) {
	srv := hungServer(t)

	var c counters

	opts := append(c.options(),
		WithBatchMaxLines(100),
		WithMaxPendingBatches(2),
		WithCloseTimeout(200*time.Millisecond),
	)

	l, _ := newLogger(t, srv.URL, opts...)

	start := time.Now()

	for i := range 10000 {
		l.Infoln("hung", i)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("10000 Infoln calls took %s: logging blocked", elapsed)
	}

	eventually(t, 5*time.Second, "drops to be reported", func() bool { return c.dropped.Load() > 0 })

	for _, err := range c.lastErrors() {
		if !errors.Is(err, ErrDropped) {
			t.Fatalf("unexpected error: %v", err)
		}
	}
}

// L4: endpoint down at start: no error/panic/exit; lines arrive once a
// server appears at that URL.
func TestL4_EndpointDownAtStart(t *testing.T) {
	url, addr := closedPortURL(t)

	var c counters

	opts := append(c.options(), WithRetryBackoff(time.Millisecond), WithBatchMaxWait(time.Minute))

	l, _ := newLogger(t, url, opts...)

	l.Infoln("lost while down")

	if err := l.Flush(); err != nil {
		t.Fatalf("Flush while down: %v", err)
	}

	if c.dropped.Load() != 1 {
		t.Fatalf("dropped = %d, want 1 (reported)", c.dropped.Load())
	}

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	if err != nil {
		t.Skipf("port %s was reused before the test could bind it: %v", addr, err)
	}

	srv := &fakeLoki{}
	srv.Server = httptest.NewUnstartedServer(http.HandlerFunc(srv.handle(t)))
	srv.Listener = ln
	srv.Start()

	t.Cleanup(srv.Close)

	l.Infoln("arrives once up")

	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}

	lines := srv.allLines()
	if len(lines) != 1 || !strings.Contains(lines[0], "arrives once up") {
		t.Fatalf("lines = %q", lines)
	}
}

// L5: 500, 500, 200 -> delivered once.
func TestL5_RetryThenDeliver(t *testing.T) {
	srv := newFakeLoki(t, func(n int64) int {
		if n <= 2 {
			return http.StatusInternalServerError
		}

		return http.StatusNoContent
	})

	var c counters

	opts := append(c.options(), WithRetryBackoff(time.Millisecond), WithBatchMaxWait(time.Minute))

	l, _ := newLogger(t, srv.URL, opts...)

	l.Infoln("retried")

	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}

	if srv.attempts.Load() != 3 || len(srv.allLines()) != 1 || c.dropped.Load() != 0 {
		t.Fatalf("attempts = %d, delivered = %d, dropped = %d; want 3, 1, 0",
			srv.attempts.Load(), len(srv.allLines()), c.dropped.Load())
	}
}

// L5: 500 forever -> exactly 3 attempts, then a reported drop; 429 -> 1
// attempt, drop; other 4xx -> 1 attempt, drop.
func TestL5_FailureClasses(t *testing.T) {
	cases := []struct {
		name     string
		code     int
		attempts int64
		reason   error
	}{
		{"500 forever", http.StatusInternalServerError, 3, ErrUnavailable},
		{"429", http.StatusTooManyRequests, 1, ErrRateLimited},
		{"400", http.StatusBadRequest, 1, ErrRejected},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeLoki(t, func(int64) int { return tc.code })

			var c counters

			opts := append(c.options(), WithRetryBackoff(time.Millisecond), WithBatchMaxWait(time.Minute))

			l, _ := newLogger(t, srv.URL, opts...)

			l.Infoln("doomed")

			if err := l.Flush(); err != nil {
				t.Fatal(err)
			}

			if got := srv.attempts.Load(); got != tc.attempts {
				t.Fatalf("attempts = %d, want %d", got, tc.attempts)
			}

			if c.dropped.Load() != 1 {
				t.Fatalf("dropped = %d, want 1", c.dropped.Load())
			}

			errs := c.lastErrors()
			if len(errs) != 1 || !errors.Is(errs[0], ErrDropped) || !errors.Is(errs[0], tc.reason) {
				t.Fatalf("errors = %v, want one ErrDropped wrapping %v", errs, tc.reason)
			}
		})
	}
}

// L6: Close with a hung server returns within its timeout; double Close is
// safe.
func TestL6_CloseBoundedAndIdempotent(t *testing.T) {
	srv := hungServer(t)

	var c counters

	o := Output(Config{URL: srv.URL, Service: testService}, level.Trace,
		append(c.options(), WithCloseTimeout(300*time.Millisecond))...)

	l := sypl.New("test", o)

	for i := range 50 {
		l.Infoln("pending", i)
	}

	start := time.Now()

	err := l.Close()

	if elapsed := time.Since(start); elapsed > 300*time.Millisecond+700*time.Millisecond {
		t.Fatalf("Close took %s, want ~300ms", elapsed)
	}

	if !errors.Is(err, ErrFlushTimeout) {
		t.Fatalf("Close = %v, want ErrFlushTimeout", err)
	}

	if err2 := l.Close(); !errors.Is(err2, ErrFlushTimeout) {
		t.Fatalf("second Close = %v, want the first outcome", err2)
	}

	eventually(t, 2*time.Second, "all 50 lines reported dropped", func() bool { return c.dropped.Load() == 50 })

	// Logging after Close neither panics nor blocks.
	l.Infoln("after close")
}

// L6: Flush delivers buffered lines to a healthy server.
func TestL6_FlushDelivers(t *testing.T) {
	srv := newFakeLoki(t, nil)

	l, _ := newLogger(t, srv.URL, WithBatchMaxWait(time.Hour))

	for i := range 5 {
		l.Infoln("buffered", i)
	}

	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}

	if got := len(srv.allLines()); got != 5 {
		t.Fatalf("delivered = %d right after Flush, want 5", got)
	}
}

// L6: Flush against a hung server is bounded by the flush timeout.
func TestL6_FlushBounded(t *testing.T) {
	srv := hungServer(t)

	l, _ := newLogger(t, srv.URL,
		WithFlushTimeout(200*time.Millisecond),
		WithCloseTimeout(100*time.Millisecond),
		WithOnError(func(error) {}),
	)

	l.Infoln("stuck")

	start := time.Now()

	if err := l.Flush(); !errors.Is(err, ErrFlushTimeout) {
		t.Fatalf("Flush = %v, want ErrFlushTimeout", err)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Flush took %s", elapsed)
	}
}

// L7: bearer token -> Authorization header; none -> no header.
func TestL7_BearerToken(t *testing.T) {
	for _, token := range []string{"s3cret", ""} {
		srv := newFakeLoki(t, nil)

		o := Output(Config{URL: srv.URL, Service: testService, BearerToken: token}, level.Trace)
		l := sypl.New("test", o)

		t.Cleanup(func() { _ = l.Close() })

		l.Infoln("auth")

		if err := l.Flush(); err != nil {
			t.Fatal(err)
		}

		reqs := srv.requests()
		if len(reqs) != 1 {
			t.Fatalf("requests = %d", len(reqs))
		}

		got, has := reqs[0].header["Authorization"]

		switch token {
		case "":
			if has {
				t.Fatalf("Authorization sent without a token: %v", got)
			}
		default:
			if reqs[0].header.Get("Authorization") != "Bearer "+token {
				t.Fatalf("Authorization = %q", reqs[0].header.Get("Authorization"))
			}
		}
	}
}

// L8: 20 concurrent loggers, -race clean, nothing lost - when the backlog
// can hold the whole burst (with the default 8-batch backlog, a slow sender
// on a loaded machine legitimately drops the oldest batches).
func TestL8_ConcurrentLoggers(t *testing.T) {
	srv := newFakeLoki(t, nil)

	o := Output(Config{URL: srv.URL, Service: testService}, level.Trace,
		WithBatchMaxLines(50), WithMaxPendingBatches(20*200/50))

	var wg sync.WaitGroup

	loggers := make([]*sypl.Sypl, 20)

	for i := range loggers {
		loggers[i] = sypl.New(fmt.Sprintf("c%d", i), o)
	}

	for i, l := range loggers {
		wg.Go(func() {
			for j := range 200 {
				l.Infoln("concurrent", i, j)
			}
		})
	}

	wg.Wait()

	if err := loggers[0].Flush(); err != nil {
		t.Fatal(err)
	}

	if err := loggers[0].Close(); err != nil {
		t.Fatal(err)
	}

	if got := len(srv.allLines()); got != 20*200 {
		t.Fatalf("delivered = %d, want %d", got, 20*200)
	}
}

// BYPASS: a server that accepts the TCP connection but never reads the body
// nor answers. Logging still returns at once; Close is bounded.
func TestBypass_BlackholeServer(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu    sync.Mutex
		conns []net.Conn
	)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			mu.Lock()
			conns = append(conns, conn) // Held open, never read, never answered.
			mu.Unlock()
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()

		mu.Lock()
		defer mu.Unlock()

		for _, c := range conns {
			_ = c.Close()
		}
	})

	var c counters

	o := Output(Config{URL: "http://" + ln.Addr().String(), Service: testService}, level.Trace,
		append(c.options(),
			WithBatchMaxBytes(64*1024),
			WithMaxPendingBatches(1),
			WithCloseTimeout(300*time.Millisecond),
		)...)

	l := sypl.New("test", o)

	big := strings.Repeat("b", 4096)

	var slowest time.Duration

	start := time.Now()

	for range 3000 {
		t0 := time.Now()

		l.Infoln(big)

		if d := time.Since(t0); d > slowest {
			slowest = d
		}
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("3000 Infoln calls took %s against a blackhole", elapsed)
	}

	if slowest > 100*time.Millisecond {
		t.Fatalf("slowest Infoln took %s", slowest)
	}

	closeStart := time.Now()

	_ = l.Close()

	if elapsed := time.Since(closeStart); elapsed > time.Second {
		t.Fatalf("Close took %s against a blackhole", elapsed)
	}

	if c.dropped.Load() == 0 {
		t.Fatal("no drop reported against a blackhole")
	}
}

// SELF-ATTACK 1: a line bigger than the batch cap is sent alone, intact; a
// receiver refusing it (413) drops it with a report, nothing else is lost.
func TestSelfAttack_OversizedLine(t *testing.T) {
	srv := newFakeLoki(t, nil)

	l, _ := newLogger(t, srv.URL, WithBatchMaxWait(time.Hour))

	l.Infoln("before")
	l.Infoln(strings.Repeat("z", 2<<20))
	l.Infoln("after")

	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}

	reqs := srv.requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3 (before | 2MB alone | after)", len(reqs))
	}

	if lines := reqs[1].lines(); len(lines) != 1 || len(lines[0]) < 2<<20 {
		t.Fatalf("oversized line was not sent alone and intact")
	}

	refusing := newFakeLoki(t, func(int64) int { return http.StatusRequestEntityTooLarge })

	var c counters

	l2, _ := newLogger(t, refusing.URL, append(c.options(), WithBatchMaxWait(time.Hour))...)

	l2.Infoln(strings.Repeat("z", 2<<20))

	if err := l2.Flush(); err != nil {
		t.Fatal(err)
	}

	if c.dropped.Load() != 1 || refusing.attempts.Load() != 1 {
		t.Fatalf("dropped = %d attempts = %d, want 1 and 1", c.dropped.Load(), refusing.attempts.Load())
	}
}

// SELF-ATTACK 2: a burst of concurrent logging during Close - no panic, no
// race, no hang.
func TestSelfAttack_BurstDuringClose(t *testing.T) {
	srv := newFakeLoki(t, nil)

	o := Output(Config{URL: srv.URL, Service: testService}, level.Trace,
		WithOnError(func(error) {}), WithCloseTimeout(time.Second))

	l := sypl.New("test", o)

	var wg sync.WaitGroup

	stop := make(chan struct{})

	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					l.Infoln("burst")
				}
			}
		})
	}

	time.Sleep(50 * time.Millisecond)

	start := time.Now()

	_ = l.Close()

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close under burst took %s", elapsed)
	}

	close(stop)
	wg.Wait()

	if len(srv.allLines()) == 0 {
		t.Fatal("nothing delivered before Close")
	}
}

// SELF-ATTACK 3: newlines and invalid UTF-8 still produce a valid push
// payload, with the line content preserved (invalid bytes -> U+FFFD).
func TestSelfAttack_NewlineAndInvalidUTF8(t *testing.T) {
	srv := newFakeLoki(t, nil)

	l, _ := newLogger(t, srv.URL, WithBatchMaxWait(time.Hour))

	l.Infoln("multi\nline\r\nmessage")
	l.Infoln("bad \xff\xfe utf8")

	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}

	lines := srv.allLines()
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}

	for _, line := range lines {
		var v map[string]any
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatalf("line is not JSON: %q", line)
		}

		if v["level"] != strings.ToLower(level.Info.String()) {
			t.Fatalf("level = %v", v["level"])
		}
	}

	if !strings.Contains(lines[0], `multi\nline`) || !strings.Contains(lines[1], "bad �") {
		t.Fatalf("content not preserved: %q", lines)
	}
}

// Invalid config never stops the app: reported once, lines dropped.
func TestInvalidConfig(t *testing.T) {
	cases := []Config{
		{Service: testService},
		{URL: "http://127.0.0.1:1"},
		{URL: "ftp://x", Service: testService},
		{URL: "://bad", Service: testService},
		{URL: "/relative", Service: testService},
	}

	for _, cfg := range cases {
		var c counters

		o := Output(cfg, level.Trace, c.options()...)
		l := sypl.New("test", o)

		l.Infoln("dropped")

		if err := l.Flush(); err != nil {
			t.Fatalf("%+v: Flush = %v", cfg, err)
		}

		if err := l.Close(); err != nil {
			t.Fatalf("%+v: Close = %v", cfg, err)
		}

		errs := c.lastErrors()
		if len(errs) < 2 || !errors.Is(errs[0], ErrInvalidConfig) || c.dropped.Load() != 1 {
			t.Fatalf("%+v: errors = %v, dropped = %d", cfg, errs, c.dropped.Load())
		}
	}
}

// The default reporter writes ONE rate-limited line to stderr.
func TestReporter_DefaultRateLimited(t *testing.T) {
	var buf bytes.Buffer

	r := &reporter{every: time.Hour, stderr: &buf}

	for range 100 {
		r.drop(1, ErrUnavailable)
	}

	if n := strings.Count(buf.String(), "\n"); n != 1 {
		t.Fatalf("stderr lines = %d, want 1: %q", n, buf.String())
	}

	r.last = time.Now().Add(-2 * time.Hour)

	r.error(ErrRejected)

	if !strings.Contains(buf.String(), "99 similar message(s) suppressed") {
		t.Fatalf("suppressed count missing: %q", buf.String())
	}

	if r.dropped.Load() != 100 {
		t.Fatalf("dropped = %d", r.dropped.Load())
	}

	// Nil and zero are no-ops.
	r.error(nil)
	r.drop(0, ErrRejected)
}

// The default stderr writer is wired when no OnError is given.
func TestDefaultReporterWired(t *testing.T) {
	s := newSettings(nil)

	if s.stderr == nil || s.onError != nil || s.reportEvery != defaultReportEvery {
		t.Fatalf("defaults = %+v", s)
	}

	var buf bytes.Buffer

	s.stderr = &buf

	o := newOutput(Config{Service: testService}, level.Trace, s)

	if err := o.Close(); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(buf.String(), "URL is required") {
		t.Fatalf("stderr = %q", buf.String())
	}
}

// Options: non-positive values keep defaults; positive values apply.
func TestOptions(t *testing.T) {
	def := newSettings(
		WithBatchMaxBytes(0), WithBatchMaxLines(-1), WithBatchMaxWait(0),
		WithBufferSize(0), WithMaxPendingBatches(0), WithHTTPTimeout(0),
		WithMaxAttempts(0), WithRetryBackoff(0), WithFlushTimeout(0), WithCloseTimeout(0),
	)

	base := newSettings()

	if def.batchMaxBytes != base.batchMaxBytes || def.batchMaxLines != base.batchMaxLines ||
		def.batchMaxWait != base.batchMaxWait || def.bufferSize != base.bufferSize ||
		def.maxPendingBatches != base.maxPendingBatches || def.httpTimeout != base.httpTimeout ||
		def.maxAttempts != base.maxAttempts || def.retryBackoff != base.retryBackoff ||
		def.flushTimeout != base.flushTimeout || def.closeTimeout != base.closeTimeout {
		t.Fatalf("non-positive options changed defaults: %+v", def)
	}

	s := newSettings(
		WithBatchMaxBytes(1), WithBatchMaxLines(2), WithBatchMaxWait(3),
		WithBufferSize(4), WithMaxPendingBatches(5), WithHTTPTimeout(6),
		WithMaxAttempts(7), WithRetryBackoff(8), WithFlushTimeout(9), WithCloseTimeout(10),
	)

	got := []int64{
		int64(s.batchMaxBytes), int64(s.batchMaxLines), int64(s.batchMaxWait),
		int64(s.bufferSize), int64(s.maxPendingBatches), int64(s.httpTimeout),
		int64(s.maxAttempts), int64(s.retryBackoff), int64(s.flushTimeout), int64(s.closeTimeout),
	}

	for i, v := range got {
		if v != int64(i+1) {
			t.Fatalf("option %d = %d, want %d", i, v, i+1)
		}
	}
}

// TLS: RootCAs trusts a test server; TLSConfig wins over RootCAs.
func TestTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))

	t.Cleanup(srv.Close)

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())

	for name, cfg := range map[string]Config{
		"RootCAs": {URL: srv.URL, Service: testService, RootCAs: pool},
		"TLSConfig": {
			URL: srv.URL, Service: testService, RootCAs: x509.NewCertPool(),
			TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig,
		},
	} {
		var c counters

		o := Output(cfg, level.Trace, c.options()...)
		l := sypl.New("test", o)

		l.Infoln("tls")

		if err := l.Flush(); err != nil {
			t.Fatal(err)
		}

		_ = l.Close()

		if c.errors.Load() != 0 {
			t.Fatalf("%s: errors = %v", name, c.lastErrors())
		}
	}

	if cfg := newTLSConfig(pool); cfg.MinVersion != tls.VersionTLS12 || cfg.RootCAs != pool {
		t.Fatalf("tls config = %+v", cfg)
	}
}

// Encode: one stream per level, gzip JSON.
func TestEncode(t *testing.T) {
	lvlInfo := strings.ToLower(level.Info.String())

	body, err := encode(&batch{entries: []entry{
		{level: lvlInfo, line: "a", ts: 1},
		{level: "error", line: "b", ts: 2},
		{level: lvlInfo, line: "c", ts: 3},
	}}, testService, "h")
	if err != nil {
		t.Fatal(err)
	}

	var req pushRequest

	gzipJSON(t, body, &req)

	if len(req.Streams) != 2 || req.Streams[0].Stream["level"] != "error" || len(req.Streams[1].Values) != 2 {
		t.Fatalf("payload = %+v", req)
	}

	if req.Streams[1].Values[1] != [2]string{"3", "c"} {
		t.Fatalf("values = %v", req.Streams[1].Values)
	}
}

// Write ignores empty lines and drops after close.
func TestClientWriteEdges(t *testing.T) {
	var c counters

	set := newSettings(c.options()...)

	cl := newClient(Config{URL: "http://127.0.0.1:1", Service: testService}, set, newReporter(set))

	if n, err := cl.Write([]byte("\n")); n != 1 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}

	if err := cl.close(time.Second); err != nil {
		t.Fatal(err)
	}

	if n, err := cl.Write([]byte(`{"level":"info"}`)); n != 16 || err != nil {
		t.Fatalf("Write after close = %d, %v", n, err)
	}

	if c.dropped.Load() != 1 || !errors.Is(c.lastErrors()[0], ErrClosed) {
		t.Fatalf("dropped = %d errs = %v", c.dropped.Load(), c.lastErrors())
	}
}

// The pending queue drops the OLDEST batch when full.
func TestBacklogDropsOldest(t *testing.T) {
	srv := hungServer(t)

	var c counters

	set := newSettings(append(c.options(), WithBatchMaxLines(1), WithMaxPendingBatches(1))...)

	cl := newClient(Config{URL: srv.URL, Service: testService}, set, newReporter(set))

	t.Cleanup(func() { _ = cl.close(50 * time.Millisecond) })

	_, _ = fmt.Fprintf(cl, `{"level":"info","n":%d}`, 0)

	eventually(t, 2*time.Second, "line 0 in flight", func() bool {
		cl.mu.Lock()
		defer cl.mu.Unlock()

		return cl.inFlightSeq != 0
	})

	for i := 1; i < 4; i++ {
		_, _ = fmt.Fprintf(cl, `{"level":"info","n":%d}`, i)
	}

	// Line 0 is in flight (hung), lines 1 and 2 were pushed out by 3.
	eventually(t, 2*time.Second, "two backlog drops", func() bool { return c.dropped.Load() == 2 })

	cl.mu.Lock()
	defer cl.mu.Unlock()

	if len(cl.pending) != 1 || !strings.Contains(cl.pending[0].entries[0].line, `"n":3`) {
		t.Fatalf("pending = %+v, want only the newest", cl.pending)
	}

	for _, err := range c.lastErrors() {
		if !errors.Is(err, ErrBacklogFull) {
			t.Fatalf("err = %v, want ErrBacklogFull", err)
		}
	}
}

// Review round 1 (Q6): the level label is the message's own level - a user
// field named "level", or a non-JSON formatter, can't change it.
func TestL1_LevelLabelIsTheMessageLevel(t *testing.T) {
	srv := newFakeLoki(t, nil)

	l, o := newLogger(t, srv.URL, WithBatchMaxWait(time.Minute))

	l.PrintWithOptions(level.Error, "spoofed", sypl.WithFields(fields.Fields{"level": "debug"}))

	if err := l.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	o.SetFormatter(formatter.Text())

	l.Warnln("text formatted")

	if err := l.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	got := map[string]string{}

	for _, r := range srv.requests() {
		for _, s := range r.payload.Streams {
			for _, v := range s.Values {
				switch {
				case strings.Contains(v[1], "spoofed"):
					got["spoofed"] = s.Stream["level"]
				case strings.Contains(v[1], "text formatted"):
					got["text"] = s.Stream["level"]
				}
			}
		}
	}

	if got["spoofed"] != strings.ToLower(level.Error.String()) || got["text"] != strings.ToLower(level.Warn.String()) {
		t.Fatalf("level labels = %v, want spoofed=error, text=warn", got)
	}
}
