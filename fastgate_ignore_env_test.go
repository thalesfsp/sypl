// Copyright 2021 The sypl Authors. All rights reserved.
// Use of this source code is governed by a MIT
// license that can be found in the LICENSE file.

package sypl

import (
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/thalesfsp/sypl/v2/fields"
	"github.com/thalesfsp/sypl/v2/flag"
	"github.com/thalesfsp/sypl/v2/formatter"
	"github.com/thalesfsp/sypl/v2/level"
	"github.com/thalesfsp/sypl/v2/message"
	"github.com/thalesfsp/sypl/v2/output"
	"github.com/thalesfsp/sypl/v2/processor"
	"github.com/thalesfsp/sypl/v2/shared"
)

func newCountingProcessor(count *atomic.Int64) processor.IProcessor {
	return processor.New("IgnoreEnvCounter", func(_ message.IMessage) error {
		count.Add(1)

		return nil
	})
}

// FastGateIgnoreEnv is opt-in: false by default, toggleable, and chainable.
func TestFastGateIgnoreEnv_DefaultOffAndToggle(t *testing.T) {
	l := New("fastgate-ignore-env-toggle")

	if l.FastGateIgnoreEnv() {
		t.Fatal("FastGateIgnoreEnv() = true on a fresh logger, want false (opt-in)")
	}

	if got := l.SetFastGateIgnoreEnv(true); got != l {
		t.Fatal("SetFastGateIgnoreEnv must return the same *Sypl for chaining")
	}

	if !l.FastGateIgnoreEnv() {
		t.Fatal("FastGateIgnoreEnv() = false after SetFastGateIgnoreEnv(true)")
	}

	l.SetFastGateIgnoreEnv(false)

	if l.FastGateIgnoreEnv() {
		t.Fatal("FastGateIgnoreEnv() = true after SetFastGateIgnoreEnv(false)")
	}
}

// Positive: with FastGate and FastGateIgnoreEnv enabled, SYPL_LEVEL=trace still
// gates out filtered messages before pipeline entry.
func TestFastGateIgnoreEnv_GatesWithLevelEnvSet(t *testing.T) {
	t.Setenv(shared.FilterEnvVar, "")
	t.Setenv(shared.LevelEnvVar, "trace")

	var count atomic.Int64

	buf, o := output.SafeBuffer(level.Info, newCountingProcessor(&count))

	l := New("fastgate-ignore-env-level", o).
		SetFastGate(true).
		SetFastGateIgnoreEnv(true)

	l.Debug("gated despite SYPL_LEVEL")
	l.Trace("trace gated despite SYPL_LEVEL")

	if got := count.Load(); got != 0 {
		t.Fatalf("processor ran %d times, want 0 (fast gate must ignore SYPL_LEVEL)", got)
	}

	if buf.String() != "" {
		t.Fatalf("unexpected output %q, want empty", buf.String())
	}

	// Allowed levels still flow through.
	l.Info("allowed info")

	if !strings.Contains(buf.String(), "allowed info") {
		t.Fatalf("allowed Info message dropped, output %q", buf.String())
	}
}

// Positive: with FastGate and FastGateIgnoreEnv enabled, SYPL_FILTER still
// gates out level-filtered messages before pipeline entry.
func TestFastGateIgnoreEnv_GatesWithFilterEnvSet(t *testing.T) {
	t.Setenv(shared.LevelEnvVar, "")
	t.Setenv(shared.FilterEnvVar, "fastgate-ignore-env-filter")

	var count atomic.Int64

	buf, o := output.SafeBuffer(level.Info, newCountingProcessor(&count))

	l := New("fastgate-ignore-env-filter", o).
		SetFastGate(true).
		SetFastGateIgnoreEnv(true)

	l.Debug("gated despite SYPL_FILTER")

	if got := count.Load(); got != 0 {
		t.Fatalf("processor ran %d times, want 0 (fast gate must ignore SYPL_FILTER)", got)
	}

	if buf.String() != "" {
		t.Fatalf("unexpected output %q, want empty", buf.String())
	}
}

// Negative: with default FastGateIgnoreEnv() == false, SYPL_LEVEL=trace still
// admits filtered messages via the slow path.
func TestFastGateIgnoreEnv_DefaultFalseAdmitsLevelEnv(t *testing.T) {
	t.Setenv(shared.FilterEnvVar, "")
	t.Setenv(shared.LevelEnvVar, "trace")

	buf, o := output.SafeBuffer(level.Info)

	l := New("fastgate-default-env", o).SetFastGate(true)

	if l.FastGateIgnoreEnv() {
		t.Fatal("FastGateIgnoreEnv() = true, want default false")
	}

	l.Debugln("admitted by SYPL_LEVEL")

	if !strings.Contains(buf.String(), "admitted by SYPL_LEVEL") {
		t.Fatalf("SYPL_LEVEL=trace with FastGateIgnoreEnv(false) dropped Debug, output %q", buf.String())
	}
}

// Negative: WithFlag(flag.Force) still bypasses the gate even when
// FastGateIgnoreEnv(true) is active.
func TestFastGateIgnoreEnv_ForceBypassesGate(t *testing.T) {
	t.Setenv(shared.LevelEnvVar, "trace")
	t.Setenv(shared.FilterEnvVar, "")

	buf, o := output.SafeBuffer(level.Info)

	l := New("fastgate-ignore-env-force", o).
		SetFastGate(true).
		SetFastGateIgnoreEnv(true)

	const forced = "forced\n"

	l.PrintWithOptions(level.Debug, forced, WithFlag(flag.Force))

	if buf.String() != forced {
		t.Fatalf("forced message produced %q, want %q", buf.String(), forced)
	}
}

// Negative: Fatal is never gated, even when FastGate and FastGateIgnoreEnv are
// enabled and all outputs are capped at None.
func TestFastGateIgnoreEnv_FatalNeverGated(t *testing.T) {
	t.Setenv(shared.LevelEnvVar, "")
	t.Setenv(shared.FilterEnvVar, "")

	_, o := output.SafeBuffer(level.None)

	l := New("fastgate-ignore-env-fatal", o).
		SetFastGate(true).
		SetFastGateIgnoreEnv(true)

	if l.fastGated(level.Fatal) {
		t.Fatal("fastGated(level.Fatal) = true, want false")
	}
}

// Inheritance: both New("child") and With(...) inherit FastGate and
// FastGateIgnoreEnv, without aliasing changes back to the parent.
func TestFastGateIgnoreEnv_Inheritance(t *testing.T) {
	_, o := output.SafeBuffer(level.Info)

	parent := New("parent", o).
		SetFastGate(true).
		SetFastGateIgnoreEnv(true)

	childNew := parent.New("child")

	if !childNew.FastGateEnabled() || !childNew.FastGateIgnoreEnv() {
		t.Fatalf(
			"New(\"child\") did not inherit settings: fastGate=%v fastGateIgnoreEnv=%v",
			childNew.FastGateEnabled(), childNew.FastGateIgnoreEnv(),
		)
	}

	childWith := parent.With(fields.Fields{"req": "1"})

	if !childWith.FastGateEnabled() || !childWith.FastGateIgnoreEnv() {
		t.Fatalf(
			"With(...) did not inherit settings: fastGate=%v fastGateIgnoreEnv=%v",
			childWith.FastGateEnabled(), childWith.FastGateIgnoreEnv(),
		)
	}

	// Mutating children must not affect parent.
	childNew.SetFastGateIgnoreEnv(false)
	childWith.SetFastGate(false).SetFastGateIgnoreEnv(false)

	if !parent.FastGateEnabled() || !parent.FastGateIgnoreEnv() {
		t.Fatalf(
			"child mutation leaked to parent: fastGate=%v fastGateIgnoreEnv=%v",
			parent.FastGateEnabled(), parent.FastGateIgnoreEnv(),
		)
	}
}

// Concurrency: toggling SetFastGateIgnoreEnv while logging must be race-clean.
func TestFastGateIgnoreEnv_Race(t *testing.T) {
	t.Setenv(shared.LevelEnvVar, "")
	t.Setenv(shared.FilterEnvVar, "")

	_, o := output.SafeBuffer(level.Info)

	l := New("fastgate-ignore-env-race", o).SetFastGate(true)

	const goroutines = 8
	const iterations = 50

	var wg sync.WaitGroup

	wg.Add(goroutines * 2)

	for g := range goroutines {
		go func() {
			defer wg.Done()

			for range iterations {
				l.SetFastGateIgnoreEnv(true)
				_ = l.FastGateIgnoreEnv()
				l.SetFastGateIgnoreEnv(false)
			}
		}()

		go func() {
			defer wg.Done()

			for j := range iterations {
				l.Debugf("g%d-m%d", g, j)
				l.Infof("g%d-m%d", g, j)
			}
		}()
	}

	wg.Wait()
}

func benchmarkFastGateIgnoreEnv(b *testing.B, ignoreEnv bool) {
	b.Helper()

	out := output.New("Discard", level.Info, io.Discard).SetFormatter(formatter.Text())

	l := New("bench-ignore-env", out).
		SetFastGate(true).
		SetFastGateIgnoreEnv(ignoreEnv)

	b.ReportAllocs()
	b.ResetTimer()

	for range b.N {
		l.Debug("benchmark gated debug message")
	}
}

// BenchmarkFastGate_Debug_CheckEnv measures gated Debug with FastGateIgnoreEnv(false).
func BenchmarkFastGate_Debug_CheckEnv(b *testing.B) {
	benchmarkFastGateIgnoreEnv(b, false)
}

// BenchmarkFastGate_Debug_IgnoreEnv measures gated Debug with FastGateIgnoreEnv(true).
func BenchmarkFastGate_Debug_IgnoreEnv(b *testing.B) {
	benchmarkFastGateIgnoreEnv(b, true)
}
