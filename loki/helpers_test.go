package loki

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thalesfsp/sypl/v2"
	"github.com/thalesfsp/sypl/v2/level"
	"github.com/thalesfsp/sypl/v2/output"
)

// testService is the `service` label used by the tests.
const testService = "svc"

// received is one decoded push request.
type received struct {
	header  http.Header
	method  string
	path    string
	payload pushRequest
	rawJSON []byte
}

// lines returns every line of the request.
func (r received) lines() []string {
	out := []string{}

	for _, s := range r.payload.Streams {
		for _, v := range s.Values {
			out = append(out, v[1])
		}
	}

	return out
}

// fakeLoki is an httptest Loki push receiver. `status` decides each
// request's response code from its 1-based attempt number.
type fakeLoki struct {
	*httptest.Server

	attempts atomic.Int64
	status   func(attempt int64) int

	mu   sync.Mutex
	reqs []received
}

// newFakeLoki starts a receiver; it's closed in t.Cleanup.
func newFakeLoki(t *testing.T, status func(attempt int64) int) *fakeLoki {
	t.Helper()

	f := &fakeLoki{status: status}

	f.Server = httptest.NewServer(http.HandlerFunc(f.handle(t)))

	t.Cleanup(f.Close)

	return f
}

// handle decodes, and records a push request.
func (f *fakeLoki) handle(t *testing.T) func(http.ResponseWriter, *http.Request) {
	t.Helper()

	return func(w http.ResponseWriter, r *http.Request) {
		n := f.attempts.Add(1)

		code := http.StatusNoContent
		if f.status != nil {
			code = f.status(n)
		}

		rec := received{header: r.Header.Clone(), method: r.Method, path: r.URL.Path}

		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Errorf("body is not gzip: %v", err)
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		rec.rawJSON, err = io.ReadAll(zr)
		if err != nil {
			t.Errorf("gunzip: %v", err)
		}

		if err := json.Unmarshal(rec.rawJSON, &rec.payload); err != nil {
			t.Errorf("body is not a JSON push payload: %v (%q)", err, rec.rawJSON)
		}

		if code >= http.StatusOK && code < http.StatusMultipleChoices {
			f.mu.Lock()
			f.reqs = append(f.reqs, rec)
			f.mu.Unlock()
		}

		w.WriteHeader(code)
	}
}

// requests returns the successfully received requests.
func (f *fakeLoki) requests() []received {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]received(nil), f.reqs...)
}

// allLines returns every successfully received line.
func (f *fakeLoki) allLines() []string {
	out := []string{}

	for _, r := range f.requests() {
		out = append(out, r.lines()...)
	}

	return out
}

// hungServer is a receiver whose handler hangs until the test ends.
func hungServer(t *testing.T) *httptest.Server {
	t.Helper()

	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(30 * time.Second):
		case <-release:
		case <-r.Context().Done():
		}

		w.WriteHeader(http.StatusNoContent)
	}))

	t.Cleanup(func() {
		close(release)
		srv.CloseClientConnections()
		srv.Close()
	})

	return srv
}

// counters collects drop and error notifications.
type counters struct {
	dropped atomic.Int64
	errors  atomic.Int64

	mu   sync.Mutex
	errs []error
}

// options returns the callback options feeding the counters.
func (c *counters) options() []Option {
	return []Option{
		WithOnDrop(func(n int) { c.dropped.Add(int64(n)) }),
		WithOnError(func(err error) {
			c.errors.Add(1)

			c.mu.Lock()
			c.errs = append(c.errs, err)
			c.mu.Unlock()
		}),
	}
}

// lastErrors returns the recorded errors.
func (c *counters) lastErrors() []error {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]error(nil), c.errs...)
}

// newLogger builds a logger with one Loki output, closed in t.Cleanup.
func newLogger(t *testing.T, url string, opts ...Option) (*sypl.Sypl, output.IOutput) {
	t.Helper()

	o := Output(Config{URL: url, Service: testService, Host: "h1"}, level.Trace, opts...)

	l := sypl.New("test", o)

	t.Cleanup(func() { _ = l.Close() })

	return l, o
}

// eventually polls `cond` until true, or fails after `d`.
func eventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(d)

	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for: %s", d, what)
		}

		time.Sleep(5 * time.Millisecond)
	}
}

// closedPortURL returns the URL of a port nothing listens on, and its
// address.
func closedPortURL(t *testing.T) (string, string) {
	t.Helper()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()

	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	return "http://" + addr, addr
}

// gzipJSON is a sanity helper decoding a gzip JSON body.
func gzipJSON(t *testing.T, body []byte, v any) {
	t.Helper()

	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	if err := json.NewDecoder(zr).Decode(v); err != nil {
		t.Fatal(err)
	}
}
