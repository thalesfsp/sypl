// Package loki provides Sypl's Grafana Loki support: an `output.IOutput`
// that ships each log line to a Loki push endpoint (`POST
// <URL>/loki/api/v1/push`, JSON push format, gzip-compressed). Anything
// speaking the Loki push API works as the receiver - Loki itself, or Grafana
// Alloy's `loki.source.api` listener.
//
// It lives in its own Go module (github.com/thalesfsp/sypl/loki/v2), like
// the `es` module, and uses only the standard library.
//
// Guarantees:
//   - It never blocks the application: lines are buffered (bounded), batched,
//     and posted by a background goroutine. When the buffers are full the
//     OLDEST lines are dropped - counted, and reported through
//     `WithOnDrop`/`WithOnError` (default: one rate-limited line on stderr).
//   - It never stops the application: construction does no network I/O, and
//     an unreachable, slow or failing endpoint never errors, panics or exits.
//   - `Flush` and `Close` are time-bounded.
//
// Labels are exactly `service`, `host` and `level`. The level comes from the
// `"level"` field of the JSON-formatted line (formatter.JSON is the default
// formatter); a line that isn't JSON, lacks the field, or carries a value
// that isn't a Sypl level, gets `level="unknown"`. Everything else
// (component, tags, fields) stays inside the JSON line.
package loki
