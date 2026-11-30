package loki

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"os"
	"time"
)

//////
// Consts, vars, and types.
//////

// Defaults.
const (
	// DefaultBatchMaxBytes is the uncompressed line bytes that trigger a send.
	DefaultBatchMaxBytes = 1 << 20

	// DefaultBatchMaxLines is the line count that triggers a send.
	DefaultBatchMaxLines = 1000

	// DefaultBatchMaxWait is the age of a batch's first line that triggers a
	// send.
	DefaultBatchMaxWait = time.Second

	// DefaultHTTPTimeout bounds each push request.
	DefaultHTTPTimeout = 5 * time.Second

	// DefaultBufferSize is the async line buffer capacity.
	DefaultBufferSize = 10000

	// DefaultMaxPendingBatches is how many sealed batches may wait for the
	// sender before the oldest is dropped.
	DefaultMaxPendingBatches = 8

	// DefaultMaxAttempts is how many times a batch is tried on a retryable
	// failure (5xx, timeout, connection error).
	DefaultMaxAttempts = 3

	// DefaultRetryBackoff is the base delay between attempts (multiplied by
	// the attempt number).
	DefaultRetryBackoff = 250 * time.Millisecond

	// DefaultFlushTimeout bounds `Flush`.
	DefaultFlushTimeout = 5 * time.Second

	// DefaultCloseTimeout bounds `Close`.
	DefaultCloseTimeout = 5 * time.Second

	// defaultReportEvery is the stderr reporter's rate limit.
	defaultReportEvery = 30 * time.Second

	// pushPath is the Loki push API path.
	pushPath = "/loki/api/v1/push"
)

var (
	// ErrDropped wraps every drop notification. Check it with `errors.Is`.
	ErrDropped = errors.New("loki: lines dropped")

	// ErrInvalidConfig is reported (and every line dropped) when the
	// configuration is unusable - e.g. missing URL or Service.
	ErrInvalidConfig = errors.New("loki: invalid config")

	// ErrRateLimited is the drop reason for a 429 response.
	ErrRateLimited = errors.New("loki: rate limited (429)")

	// ErrRejected is the drop reason for a non-429 4xx response.
	ErrRejected = errors.New("loki: push rejected")

	// ErrUnavailable is the drop reason after every attempt failed with a
	// retryable error (5xx, timeout, connection error).
	ErrUnavailable = errors.New("loki: endpoint unavailable")

	// ErrBacklogFull is the drop reason for the oldest queued batch when the
	// sender falls behind (see `WithMaxPendingBatches`).
	ErrBacklogFull = errors.New("loki: sender backlog full")

	// ErrClosed is the drop reason for lines written, or still queued, when
	// the output closes.
	ErrClosed = errors.New("loki: output closed")

	// ErrFlushTimeout is returned by Flush/Close when buffered lines weren't
	// resolved (delivered or dropped) in time.
	ErrFlushTimeout = errors.New("loki: flush timed out")
)

// Config is the Loki output configuration.
type Config struct {
	// URL is the base URL of the receiver, e.g. `http://127.0.0.1:3500`.
	// Required. The push path (`/loki/api/v1/push`) is appended.
	URL string

	// Service is the `service` label. Required.
	Service string

	// Host is the `host` label. Default: `os.Hostname()`.
	Host string

	// BearerToken, when set, is sent as `Authorization: Bearer <token>`.
	BearerToken string

	// RootCAs, when set (and TLSConfig isn't), trusts these CAs for HTTPS.
	RootCAs *x509.CertPool

	// TLSConfig, when set, is used as-is for HTTPS (it wins over RootCAs).
	TLSConfig *tls.Config
}

// settings is the resolved option set.
type settings struct {
	batchMaxBytes     int
	batchMaxLines     int
	batchMaxWait      time.Duration
	bufferSize        int
	closeTimeout      time.Duration
	flushTimeout      time.Duration
	httpTimeout       time.Duration
	maxAttempts       int
	maxPendingBatches int
	onDrop            func(n int)
	onError           func(err error)
	reportEvery       time.Duration
	retryBackoff      time.Duration
	stderr            io.Writer
}

// Option configures the Loki output.
type Option func(*settings)

//////
// Options.
//////

// WithBatchMaxBytes sets the uncompressed line bytes that trigger a send.
// Non-positive values keep the default (1 MiB). A single line bigger than
// this is sent alone.
func WithBatchMaxBytes(n int) Option {
	return func(s *settings) {
		if n > 0 {
			s.batchMaxBytes = n
		}
	}
}

// WithBatchMaxLines sets the line count that triggers a send. Non-positive
// values keep the default (1000).
func WithBatchMaxLines(n int) Option {
	return func(s *settings) {
		if n > 0 {
			s.batchMaxLines = n
		}
	}
}

// WithBatchMaxWait sets how long after its first line a batch is sent.
// Non-positive values keep the default (1 s).
func WithBatchMaxWait(d time.Duration) Option {
	return func(s *settings) {
		if d > 0 {
			s.batchMaxWait = d
		}
	}
}

// WithBufferSize sets the async line buffer capacity (oldest dropped when
// full). Non-positive values keep the default (10000).
func WithBufferSize(n int) Option {
	return func(s *settings) {
		if n > 0 {
			s.bufferSize = n
		}
	}
}

// WithMaxPendingBatches sets how many sealed batches may wait for the
// sender before the oldest is dropped. Non-positive values keep the default
// (8).
func WithMaxPendingBatches(n int) Option {
	return func(s *settings) {
		if n > 0 {
			s.maxPendingBatches = n
		}
	}
}

// WithHTTPTimeout bounds each push request. Non-positive values keep the
// default (5 s).
func WithHTTPTimeout(d time.Duration) Option {
	return func(s *settings) {
		if d > 0 {
			s.httpTimeout = d
		}
	}
}

// WithMaxAttempts sets how many times a batch is tried on a retryable
// failure. Non-positive values keep the default (3).
func WithMaxAttempts(n int) Option {
	return func(s *settings) {
		if n > 0 {
			s.maxAttempts = n
		}
	}
}

// WithRetryBackoff sets the base delay between attempts - attempt N waits
// N times it. Non-positive values keep the default (250 ms).
func WithRetryBackoff(d time.Duration) Option {
	return func(s *settings) {
		if d > 0 {
			s.retryBackoff = d
		}
	}
}

// WithFlushTimeout bounds `Flush`. Non-positive values keep the default
// (5 s).
func WithFlushTimeout(d time.Duration) Option {
	return func(s *settings) {
		if d > 0 {
			s.flushTimeout = d
		}
	}
}

// WithCloseTimeout bounds `Close`. Non-positive values keep the default
// (5 s).
func WithCloseTimeout(d time.Duration) Option {
	return func(s *settings) {
		if d > 0 {
			s.closeTimeout = d
		}
	}
}

// WithOnDrop sets a callback receiving the number of lines dropped by each
// drop event. It may be called concurrently, and must not block.
func WithOnDrop(f func(n int)) Option {
	return func(s *settings) {
		s.onDrop = f
	}
}

// WithOnError sets a callback receiving every failure - drop reasons wrap
// `ErrDropped`. It replaces the default handler (one rate-limited line on
// stderr). It may be called concurrently, and must not block.
func WithOnError(f func(err error)) Option {
	return func(s *settings) {
		s.onError = f
	}
}

//////
// Helpers.
//////

// newSettings returns the defaults with `opts` applied.
func newSettings(opts ...Option) *settings {
	s := &settings{
		batchMaxBytes:     DefaultBatchMaxBytes,
		batchMaxLines:     DefaultBatchMaxLines,
		batchMaxWait:      DefaultBatchMaxWait,
		bufferSize:        DefaultBufferSize,
		closeTimeout:      DefaultCloseTimeout,
		flushTimeout:      DefaultFlushTimeout,
		httpTimeout:       DefaultHTTPTimeout,
		maxAttempts:       DefaultMaxAttempts,
		maxPendingBatches: DefaultMaxPendingBatches,
		reportEvery:       defaultReportEvery,
		retryBackoff:      DefaultRetryBackoff,
		stderr:            os.Stderr,
	}

	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	return s
}
