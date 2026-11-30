# sypl

[![Go](https://github.com/thalesfsp/sypl/actions/workflows/go.yml/badge.svg)](https://github.com/thalesfsp/sypl/actions/workflows/go.yml)

`sypl` provides a **S**imple **Y**et **P**owerful **L**ogger built on top of the Golang sypl. A sypl logger can have many `Output`s, and each `Output` is responsible for writing to a specified destination. Each `Output` can have multiple `Processor`s, which run in isolation manipulating the log message. The order of execution is important, and is according to the registering (add) order. These features allow `sypl` to fit into many different logging flows.

## Install

Requires Go 1.26.11 or newer. Local development and CI use Go 1.27.4
(pinned in `mise.toml`); both modules keep their existing v2 import paths.

`$ go get github.com/thalesfsp/sypl/v2`

Logging to ElasticSearch? It's a separate module: `$ go get github.com/thalesfsp/sypl/es/v2`

### Loki

Shipping to Grafana Loki (or Grafana Alloy's `loki.source.api`)? It's a
separate, stdlib-only module: `$ go get github.com/thalesfsp/sypl/loki/v2`

```go
logger := sypl.New("checkout", loki.Output(loki.Config{
	URL:     "http://127.0.0.1:3500", // Loki / Alloy push receiver.
	Service: "checkout-api",
}, level.Info))
defer logger.Close() // Flushes - bounded (5 s by default).
```

Lines are JSON-formatted, labelled exactly `service`, `host`, `level`, and
batched (1 MiB / 1000 lines / 1 s) into gzip pushes by a background
goroutine. It never blocks nor stops the app: an unreachable or slow
endpoint makes it drop the oldest lines - counted, and reported via
`loki.WithOnDrop` / `loki.WithOnError` (default: one rate-limited stderr
line).

> Upgrading from v1? See [MIGRATION-V2.md](MIGRATION-V2.md) — three breaking changes, mostly mechanical.

### Specific version

Example: `$ go get github.com/thalesfsp/sypl/v2@v2.0.0`

## Usage

See [`example_test.go`](example_test.go), and [`sypl_test.go`](sypl_test.go) file.

### Highlights

- Multi-output, multi-processor pipeline: route one message to console,
  files, Elasticsearch, buffers — each with its own level, processors, and
  formatter.
- Hot path: opt-in fast gate (`SetFastGate(true)`) makes filtered-out levels
  cost ~zero allocations; lazy message identity; benchmarks in-repo.
- Structured logging: `With(fields)` derived loggers, `Infow`-style
  key-value printers, context helpers with a pluggable tracing extractor,
  and a bidirectional [`log/slog` bridge](syplslog/) (`slogtest`-verified).
- Reliability: `output.Async` buffered wrapper (drop policies, panic
  containment), Elasticsearch `_bulk` indexing, self-healing size-based file
  rotation, `Flush`/`Close` lifecycle with a time-bounded flush on `Fatal`,
  and an error handler for output write failures.
- Security: `processor.Redact` masks secrets (bearer tokens, JWTs,
  passwords, API keys, plus your own patterns) before any output writes them.
- Operability: sampling, rate-limiting, and dedup processors; `SYPL_LEVEL` /
  `SYPL_FILTER` runtime env-var overrides; a `Recorder` output for test
  assertions.

### Documentation

Run `$ make doc` or check out [online](https://pkg.go.dev/github.com/thalesfsp/sypl/v2).

## How it works

A picture worth thousand words.

![high-level-arch](resources/sypl.svg)

## Development

Check out [CONTRIBUTION](CONTRIBUTION.md).

### Release

1. Update [CHANGELOG](CHANGELOG.md) accordingly.
2. Once changes from MR are merged.
3. Tag and release.

## Roadmap

Check out [CHANGELOG](CHANGELOG.md).
