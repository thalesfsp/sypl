package loki

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thalesfsp/sypl/v2/level"
)

//////
// Consts, vars, and types.
//////

// unknownLevel is the `level` label of a line without a recognizable level.
const unknownLevel = "unknown"

// maxErrorBody caps how much of an error response body is reported.
const maxErrorBody = 512

// knownLevels are the accepted `level` label values - anything else maps to
// `unknown`, bounding the label's cardinality (a user field named "level"
// can override the formatter's value).
var knownLevels = func() map[string]struct{} {
	m := map[string]struct{}{}

	for _, name := range level.LevelsNames() {
		m[strings.ToLower(name)] = struct{}{}
	}

	return m
}()

// entry is one log line.
type entry struct {
	level string
	line  string
	ts    int64
}

// batch is a set of lines posted in one request.
type batch struct {
	entries []entry
	bytes   int
	seq     uint64
}

// pushRequest is the Loki JSON push payload.
type pushRequest struct {
	Streams []pushStream `json:"streams"`
}

// pushStream is one stream (label set) of a push payload.
type pushStream struct {
	Stream map[string]string `json:"stream"`
	Values [][2]string       `json:"values"`
}

// client batches lines, and posts them from a single sender goroutine. Its
// `Write` only appends to the current batch - it never performs I/O, and
// never waits on the sender.
type client struct {
	cfgErr     error
	host       string
	httpClient *http.Client
	pushURL    string
	rep        *reporter
	service    string
	set        *settings
	token      string

	// nextLevel is the level of the message being written, handed over by
	// `innerOutput.Write` - empty when unknown (then parsed from the line).
	nextLevel atomic.Pointer[string]

	mu sync.Mutex

	closed      bool
	cur         *batch
	curTimer    *time.Timer
	dropReason  error
	dropPending int
	inFlightSeq uint64
	lastTS      int64
	pending     []*batch
	progress    chan struct{}
	sealedSeq   uint64

	closeOnce sync.Once
	stopOnce  sync.Once
	closeErr  error
	done      chan struct{}
	stop      chan struct{}
	wake      chan struct{}
}

// newClient is the client factory. It does no network I/O, and never
// fails: an unusable config is reported, and makes every line drop.
func newClient(cfg Config, set *settings, rep *reporter) *client {
	c := &client{
		done:     make(chan struct{}),
		host:     cfg.Host,
		progress: make(chan struct{}),
		rep:      rep,
		service:  cfg.Service,
		set:      set,
		stop:     make(chan struct{}),
		token:    cfg.BearerToken,
		wake:     make(chan struct{}, 1),
	}

	if c.host == "" {
		h, err := os.Hostname()
		if err != nil || h == "" {
			h = unknownLevel
		}

		c.host = h
	}

	c.pushURL, c.cfgErr = pushURLFrom(cfg)

	if c.cfgErr == nil && cfg.Service == "" {
		c.cfgErr = fmt.Errorf("%w: Service is required", ErrInvalidConfig)
	}

	if c.cfgErr != nil {
		rep.error(c.cfgErr)
	}

	transport, ok := http.DefaultTransport.(*http.Transport)
	if ok {
		transport = transport.Clone()
	} else {
		transport = &http.Transport{}
	}

	switch {
	case cfg.TLSConfig != nil:
		transport.TLSClientConfig = cfg.TLSConfig
	case cfg.RootCAs != nil:
		transport.TLSClientConfig = newTLSConfig(cfg.RootCAs)
	}

	c.httpClient = &http.Client{Timeout: set.httpTimeout, Transport: transport}

	go c.run()

	return c
}

//////
// Write path.
//////

// Write appends one formatted line to the current batch, sealing it when a
// size or count limit is reached. It never blocks on I/O, and never fails -
// problems are reported, never returned.
func (c *client) Write(p []byte) (int, error) {
	n := len(p)

	line := strings.TrimRight(string(p), "\r\n")
	if line == "" {
		return n, nil
	}

	if c.droppedInvalid() {
		return n, nil
	}

	lvl := c.levelFor(line)
	now := time.Now().UnixNano()

	c.mu.Lock()

	if c.closed {
		c.mu.Unlock()

		c.rep.drop(1, ErrClosed)

		return n, nil
	}

	// Strictly increasing timestamps: the receiver keeps every line.
	if now <= c.lastTS {
		now = c.lastTS + 1
	}

	c.lastTS = now

	if c.cur != nil && c.cur.bytes+len(line) > c.set.batchMaxBytes {
		c.sealLocked()
	}

	if c.cur == nil {
		c.startBatchLocked()
	}

	c.cur.entries = append(c.cur.entries, entry{level: lvl, line: line, ts: now})
	c.cur.bytes += len(line)

	if len(c.cur.entries) >= c.set.batchMaxLines || c.cur.bytes >= c.set.batchMaxBytes {
		c.sealLocked()
	}

	c.unlockAndReport()

	return n, nil
}

// setNextLevel records the level of the message about to be written.
func (c *client) setNextLevel(lvl string) {
	c.nextLevel.Store(&lvl)
}

// levelFor returns the label of `line`: the level handed over by the
// output - the message's own level - else the one parsed from the line.
func (c *client) levelFor(line string) string {
	if p := c.nextLevel.Load(); p != nil && *p != "" {
		if _, ok := knownLevels[*p]; ok {
			return *p
		}

		return unknownLevel
	}

	return levelOf(line)
}

// droppedInvalid drops (and reports) a line when the config is unusable.
func (c *client) droppedInvalid() bool {
	if c.cfgErr == nil {
		return false
	}

	c.rep.drop(1, c.cfgErr)

	return true
}

// seal hands the current batch to the sender, without waiting.
func (c *client) seal() {
	c.mu.Lock()
	c.sealLocked()
	c.unlockAndReport()
}

// flush seals the current batch, and waits - up to `timeout` - until every
// batch sealed so far was resolved (delivered, or dropped).
func (c *client) flush(timeout time.Duration) error {
	c.mu.Lock()
	c.sealLocked()

	target := c.sealedSeq

	c.unlockAndReport()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		c.mu.Lock()

		if c.minUnresolvedLocked() > target {
			c.mu.Unlock()

			return nil
		}

		progress := c.progress

		c.mu.Unlock()

		select {
		case <-progress:
		case <-c.done:
			return nil
		case <-timer.C:
			return ErrFlushTimeout
		}
	}
}

// close flushes - up to `timeout` - then stops the sender, dropping (and
// reporting) whatever is still queued. Idempotent.
func (c *client) close(timeout time.Duration) error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()

		c.closeErr = c.flush(timeout)

		c.stopOnce.Do(func() { close(c.stop) })

		<-c.done
	})

	return c.closeErr
}

// abort stops the sender at once - in-flight requests are cancelled, and
// queued, and later, lines are dropped (and reported). It doesn't wait.
func (c *client) abort() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()

	c.stopOnce.Do(func() { close(c.stop) })
}

//////
// Locked helpers - the caller holds `mu`.
//////

// startBatchLocked opens a new current batch, and arms its age trigger.
func (c *client) startBatchLocked() {
	b := &batch{}

	c.cur = b
	c.curTimer = time.AfterFunc(c.set.batchMaxWait, func() {
		c.mu.Lock()

		if c.cur == b {
			c.sealLocked()
		}

		c.unlockAndReport()
	})
}

// sealLocked moves the current batch to the pending queue, dropping the
// oldest pending batch when the queue is full.
func (c *client) sealLocked() {
	if c.cur == nil {
		return
	}

	if c.curTimer != nil {
		c.curTimer.Stop()
		c.curTimer = nil
	}

	c.sealedSeq++
	c.cur.seq = c.sealedSeq

	if len(c.pending) >= c.set.maxPendingBatches {
		oldest := c.pending[0]

		c.pending[0] = nil
		c.pending = c.pending[1:]

		c.addDropLocked(len(oldest.entries), ErrBacklogFull)
		c.notifyProgressLocked()
	}

	c.pending = append(c.pending, c.cur)
	c.cur = nil

	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// addDropLocked records dropped lines, reported once `mu` is released.
func (c *client) addDropLocked(n int, reason error) {
	c.dropPending += n
	c.dropReason = reason
}

// notifyProgressLocked wakes every flush waiter.
func (c *client) notifyProgressLocked() {
	close(c.progress)

	c.progress = make(chan struct{})
}

// minUnresolvedLocked returns the lowest batch sequence not yet resolved,
// or `sealedSeq+1` when everything resolved.
func (c *client) minUnresolvedLocked() uint64 {
	if c.inFlightSeq != 0 {
		return c.inFlightSeq
	}

	if len(c.pending) > 0 {
		return c.pending[0].seq
	}

	return c.sealedSeq + 1
}

// unlockAndReport releases `mu`, then reports drops recorded under it.
func (c *client) unlockAndReport() {
	n, reason := c.dropPending, c.dropReason

	c.dropPending, c.dropReason = 0, nil

	c.mu.Unlock()

	c.rep.drop(n, reason)
}

//////
// Sender.
//////

// run is the sender goroutine: it posts pending batches, in order, until
// stopped. On stop, in-flight requests are aborted, and queued batches are
// dropped (and reported).
func (c *client) run() {
	defer close(c.done)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		select {
		case <-c.stop:
			cancel()
		case <-ctx.Done():
		}
	}()

	for {
		b := c.next()

		if b == nil {
			select {
			case <-c.wake:
				continue
			case <-c.stop:
				c.dropQueued()

				return
			}
		}

		c.deliver(ctx, b)

		c.mu.Lock()
		c.inFlightSeq = 0
		c.notifyProgressLocked()
		c.mu.Unlock()
	}
}

// next pops the oldest pending batch, marking it in flight - nil if none.
func (c *client) next() *batch {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.pending) == 0 {
		return nil
	}

	b := c.pending[0]

	c.pending[0] = nil
	c.pending = c.pending[1:]
	c.inFlightSeq = b.seq

	return b
}

// dropQueued drops every pending batch, and the current one.
func (c *client) dropQueued() {
	c.mu.Lock()

	c.sealLocked()

	for _, b := range c.pending {
		c.addDropLocked(len(b.entries), ErrClosed)
	}

	c.pending = nil

	c.notifyProgressLocked()
	c.unlockAndReport()
}

// deliver posts `b`, retrying retryable failures. Whatever isn't delivered
// is dropped, and reported.
func (c *client) deliver(ctx context.Context, b *batch) {
	body, err := encode(b, c.service, c.host)
	if err != nil {
		c.rep.drop(len(b.entries), err)

		return
	}

	var lastErr error

	for attempt := 1; attempt <= c.set.maxAttempts; attempt++ {
		retry, err := c.post(ctx, body)
		if err == nil {
			return
		}

		lastErr = err

		if !retry || ctx.Err() != nil || attempt == c.set.maxAttempts {
			break
		}

		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(attempt) * c.set.retryBackoff):
		}
	}

	c.rep.drop(len(b.entries), lastErr)
}

// post sends one push request. It returns whether the failure, if any, is
// worth retrying.
func (c *client) post(ctx context.Context, body []byte) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.pushURL, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("User-Agent", "sypl-loki")

	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, fmt.Errorf("%w: %w", ErrClosed, err)
		}

		return true, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	defer resp.Body.Close()

	msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))

	// Drain (bounded by the client timeout) so the connection is reused.
	_, _ = io.Copy(io.Discard, resp.Body)

	switch {
	case resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices:
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return false, ErrRateLimited
	case resp.StatusCode >= http.StatusInternalServerError:
		return true, fmt.Errorf("%w: status %d: %s", ErrUnavailable, resp.StatusCode, bytes.TrimSpace(msg))
	default:
		return false, fmt.Errorf("%w: status %d: %s", ErrRejected, resp.StatusCode, bytes.TrimSpace(msg))
	}
}

//////
// Helpers.
//////

// pushURLFrom validates the base URL, and appends the push path.
func pushURLFrom(cfg Config) (string, error) {
	if cfg.URL == "" {
		return "", fmt.Errorf("%w: URL is required", ErrInvalidConfig)
	}

	u, err := url.Parse(cfg.URL)
	if err != nil {
		return "", fmt.Errorf("%w: URL: %w", ErrInvalidConfig, err)
	}

	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%w: URL must be http(s)://host[:port], got %q", ErrInvalidConfig, cfg.URL)
	}

	return strings.TrimRight(u.String(), "/") + pushPath, nil
}

// levelOf extracts the `level` label value from a JSON line.
func levelOf(line string) string {
	if !strings.HasPrefix(line, "{") {
		return unknownLevel
	}

	var v struct {
		Level string `json:"level"`
	}

	if err := json.Unmarshal([]byte(line), &v); err != nil {
		return unknownLevel
	}

	lvl := strings.ToLower(v.Level)

	if _, ok := knownLevels[lvl]; !ok {
		return unknownLevel
	}

	return lvl
}

// encode builds the gzip-compressed JSON push payload - one stream per
// distinct level. Invalid UTF-8 is coerced to U+FFFD by encoding/json, so
// the payload is always valid JSON.
func encode(b *batch, service, host string) ([]byte, error) {
	byLevel := map[string][][2]string{}

	for _, e := range b.entries {
		byLevel[e.level] = append(byLevel[e.level], [2]string{strconv.FormatInt(e.ts, 10), e.line})
	}

	levels := make([]string, 0, len(byLevel))

	for l := range byLevel {
		levels = append(levels, l)
	}

	sort.Strings(levels)

	req := pushRequest{Streams: make([]pushStream, 0, len(levels))}

	for _, l := range levels {
		req.Streams = append(req.Streams, pushStream{
			Stream: map[string]string{"service": service, "host": host, "level": l},
			Values: byLevel[l],
		})
	}

	raw, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("loki: encode: %w", err)
	}

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)

	if _, err := zw.Write(raw); err != nil {
		return nil, fmt.Errorf("loki: gzip: %w", err)
	}

	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("loki: gzip: %w", err)
	}

	return buf.Bytes(), nil
}
