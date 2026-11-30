// Copyright 2021 The sypl Authors. All rights reserved.
// Use of this source code is governed by a MIT
// license that can be found in the LICENSE file.

package processor_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/thalesfsp/sypl/v2"
	"github.com/thalesfsp/sypl/v2/fields"
	"github.com/thalesfsp/sypl/v2/formatter"
	"github.com/thalesfsp/sypl/v2/level"
	"github.com/thalesfsp/sypl/v2/message"
	"github.com/thalesfsp/sypl/v2/output"
	"github.com/thalesfsp/sypl/v2/processor"
	"github.com/thalesfsp/sypl/v2/safebuffer"
)

const (
	redacted   = processor.DefaultRedactReplacement
	bob        = "bob"
	bearerZZZ  = "Bearer zzz"
	pwdKey     = "password"
	noteMasked = "Bearer " + redacted
	authMasked = "Authorization: " + redacted
)

// redactContent runs Redact (with `opts`) on a message with content `in`,
// returning the processed content.
func redactContent(t *testing.T, in string, opts ...processor.RedactOption) string {
	t.Helper()

	m := message.New(level.Info, in)

	if err := processor.Redact(opts...).Run(m); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	return m.GetContent().GetProcessed()
}

// jsonOutput returns a logger whose single output uses Redact, and the JSON
// formatter, writing into the returned buffer.
func jsonOutput(opts ...processor.RedactOption) (*safebuffer.Buffer, *sypl.Sypl) {
	buf, o := output.SafeBuffer(level.Trace, processor.Redact(opts...))
	o.SetFormatter(formatter.JSON())

	return buf, sypl.New("redact", o)
}

// A1: a bearer token never reaches the JSON output.
func TestRedact_A1_BearerThroughJSONOutput(t *testing.T) {
	buf, l := jsonOutput()

	l.Println(level.Info, "Authorization: Bearer abc.def-123")

	got := buf.String()

	if strings.Contains(got, "abc.def-123") {
		t.Fatalf("token leaked: %q", got)
	}

	if !strings.Contains(got, authMasked) {
		t.Fatalf("expected masked header, got %q", got)
	}
}

// A1/A2/A3 at the content level, plus the scheme rule on its own.
func TestRedact_Content(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"A1 authorization header", "Authorization: Bearer abc.def-123", authMasked},
		{"A1 bare bearer", "sending Bearer abc.def-123 now", "sending Bearer [REDACTED] now"},
		{"basic", "using basic dXNlcjpwYXNz== ok", "using basic [REDACTED] ok"},
		{
			"A2 jwt in prose",
			"the jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig_part-1 was rejected",
			"the jwt [REDACTED] was rejected",
		},
		{"A3 key=value", "login password=hunter2 ok", "login password=[REDACTED] ok"},
		{"A3 json", `{"api_key":"sk-live-123","user":"bob"}`, `{"api_key":"[REDACTED]","user":"bob"}`},
		{"A3 key: value", "token: xyz", "token: [REDACTED]"},
		{"A3 quoted with spaces", `client_secret="a b c" next`, `client_secret="[REDACTED]" next`},
		{"single quoted", "pwd='a b' x", "pwd='[REDACTED]' x"},
		{"suffix _token", "refresh_token=r1 github_key=k1", "refresh_token=[REDACTED] github_key=[REDACTED]"},
		{"api-key dash", "api-key=v1", "api-key=[REDACTED]"},
		{"multiple pairs", "user=bob password=p1 secret=s1", "user=bob password=[REDACTED] secret=[REDACTED]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := redactContent(t, tt.in); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// A4: negative set - nothing that merely looks like a sensitive key changes.
func TestRedact_A4_Unchanged(t *testing.T) {
	for _, in := range []string{
		"monkey=banana",
		"keyboard=us",
		"tokenizer=bpe",
		"the password is wrong",
		pwdKey,
		"session_id=42",
		"hello world",
		"",
	} {
		if got := redactContent(t, in); got != in {
			t.Errorf("%q changed to %q", in, got)
		}
	}
}

// Bypass attempts against rule 3: spacing, case, URL query, JSON-escaping,
// and an `=` inside the value.
func TestRedact_BypassAttempts(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"PASSWORD = hunter2", "PASSWORD = [REDACTED]"},
		{`Token:"x"`, `Token:"[REDACTED]"`},
		{"GET /cb?token=abc&x=1", "GET /cb?token=[REDACTED]&x=1"},
		{`{\"password\":\"x y\"}`, `{\"password\":\"[REDACTED]\"}`},
		{"token=ab=cd tail", "token=[REDACTED] tail"},
		{"PassWord\t=\thunter2", "PassWord\t=\t[REDACTED]"},
		{`"secret": "with \"escaped\" quote"`, `"secret": "[REDACTED]"`},
		{"x-auth_token=t1", "x-auth_token=[REDACTED]"},
	}

	for _, tt := range tests {
		if got := redactContent(t, tt.in); got != tt.want {
			t.Errorf("%q: got %q, want %q", tt.in, got, tt.want)
		}
	}
}

// A JWT split across lines is not a JWT any more - each line is checked on
// its own, and the header segment alone is not masked. Documents the limit.
func TestRedact_JWTSplitAcrossLines(t *testing.T) {
	in := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.\nsig"

	if got := redactContent(t, in); got != "[REDACTED]\nsig" {
		t.Errorf("got %q", got)
	}
}

// A5: fields are masked, and the caller's map is never mutated.
func TestRedact_A5_FieldsNotMutated(t *testing.T) {
	caller := fields.Fields{
		pwdKey:   123,
		"user":   bob,
		"note":   bearerZZZ,
		"nested": map[string]interface{}{"api_key": "k", "ok": "v"},
	}

	m := message.New(level.Info, "x")
	m.SetFields(caller)

	if err := processor.Redact().Run(m); err != nil {
		t.Fatal(err)
	}

	got := m.GetFields()

	if got[pwdKey] != redacted || got["user"] != bob || got["note"] != noteMasked {
		t.Fatalf("unexpected fields: %v", got)
	}

	if nested, _ := got["nested"].(map[string]interface{}); nested["api_key"] != redacted || nested["ok"] != "v" {
		t.Fatalf("unexpected nested: %v", got["nested"])
	}

	if caller[pwdKey] != 123 || caller["note"] != bearerZZZ {
		t.Fatalf("caller map mutated: %v", caller)
	}

	if caller["nested"].(map[string]interface{})["api_key"] != "k" {
		t.Fatalf("caller nested map mutated: %v", caller["nested"])
	}
}

// A5 end to end: the JSON line carries the masked fields.
func TestRedact_A5_FieldsThroughJSONOutput(t *testing.T) {
	buf, l := jsonOutput()

	caller := fields.Fields{pwdKey: 123, "user": bob, "note": bearerZZZ}

	l.PrintWithOptions(level.Info, "login", sypl.WithFields(caller))

	var got map[string]interface{}
	if err := json.Unmarshal([]byte(buf.String()), &got); err != nil {
		t.Fatalf("invalid JSON %q: %v", buf.String(), err)
	}

	if got[pwdKey] != redacted || got["user"] != bob || got["note"] != noteMasked {
		t.Fatalf("unexpected JSON: %v", got)
	}

	if caller[pwdKey] != 123 || caller["note"] != bearerZZZ {
		t.Fatalf("caller map mutated: %v", caller)
	}
}

// A6: project-specific patterns, extra keys, and a custom replacement.
func TestRedact_A6_Options(t *testing.T) {
	mrn := regexp.MustCompile(`\bMRN-\d{6}\b`)

	if got := redactContent(t, "patient MRN-123456 seen"); got != "patient MRN-123456 seen" {
		t.Errorf("without option: got %q", got)
	}

	got := redactContent(t, "patient MRN-123456 seen", processor.RedactWithPatterns(mrn))
	if got != "patient [REDACTED] seen" {
		t.Errorf("with pattern: got %q", got)
	}

	if got := redactContent(t, "dob=1990-01-01", processor.RedactWithKeys("dob")); got != "dob=[REDACTED]" {
		t.Errorf("with key: got %q", got)
	}

	// Extra keys are literal: regexp syntax in them is not interpreted.
	if got := redactContent(t, "ab=1 a.b=2", processor.RedactWithKeys("a.b")); got != "ab=1 a.b=[REDACTED]" {
		t.Errorf("literal key: got %q", got)
	}

	got = redactContent(t, "password=x Bearer y", processor.RedactWithReplacement("$1***"))
	if got != "password=$1*** Bearer $1***" {
		t.Errorf("replacement: got %q", got)
	}

	m := message.New(level.Info, "x")
	m.SetFields(fields.Fields{"dob": "1990", "chart": "MRN-654321"})

	if err := processor.Redact(processor.RedactWithKeys("DOB"), processor.RedactWithPatterns(mrn)).Run(m); err != nil {
		t.Fatal(err)
	}

	if f := m.GetFields(); f["dob"] != "[REDACTED]" || f["chart"] != "[REDACTED]" {
		t.Errorf("fields: got %v", f)
	}
}

// A7: two outputs, one with Redact, one without. Each output gets its own
// message copy, so the redacted one has no secret, and the other shows the
// raw secret - Redact on one output does not affect the other.
func TestRedact_A7_TwoOutputs(t *testing.T) {
	var redBuf, rawBuf safebuffer.Buffer

	redOut := output.New("redacted", level.Trace, &redBuf, processor.Redact())
	redOut.SetFormatter(formatter.JSON())

	rawOut := output.New("raw", level.Trace, &rawBuf)
	rawOut.SetFormatter(formatter.JSON())

	// Raw output first, so it would see any mutation made by Redact if
	// outputs shared one message.
	l := sypl.New("two", rawOut, redOut)

	l.PrintWithOptions(level.Info, "password=hunter2", sypl.WithField("token", "t0k"))

	if red := redBuf.String(); strings.Contains(red, "hunter2") || strings.Contains(red, "t0k") ||
		!strings.Contains(red, "password=[REDACTED]") {
		t.Fatalf("redacted output wrong: %q", red)
	}

	if raw := rawBuf.String(); !strings.Contains(raw, "password=hunter2") || !strings.Contains(raw, `"token":"t0k"`) {
		t.Fatalf("raw output unexpectedly changed: %q", raw)
	}
}

// A8: one Redact processor shared by 50 concurrent loggers' writes.
func TestRedact_A8_Concurrent(t *testing.T) {
	buf, l := jsonOutput()

	var wg sync.WaitGroup

	for i := range 50 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			l.PrintWithOptions(level.Info, fmt.Sprintf("password=p%d", i),
				sypl.WithField("token", fmt.Sprintf("t%d", i)))
		}()
	}

	wg.Wait()

	got := buf.String()

	if n := strings.Count(got, "\n"); n != 50 {
		t.Fatalf("got %d lines, want 50", n)
	}

	if regexp.MustCompile(`"p\d+|"t\d+"`).MatchString(got) || strings.Contains(got, "password=p") {
		t.Fatalf("secret leaked: %q", got)
	}
}

// Redact masks secrets, before any formatter, or output sees them.
func ExampleRedact() {
	l := sypl.New("app", output.New("console", level.Info, os.Stdout,
		processor.Redact(processor.RedactWithPatterns(regexp.MustCompile(`\bMRN-\d{6}\b`))),
	))

	l.Infoln("login password=hunter2 for MRN-123456 with Bearer abc.def")

	// Output:
	// login password=[REDACTED] for [REDACTED] with Bearer [REDACTED]
}

// Review round 1 (Q1): authorization values whatever their scheme or
// wrapping - including Go's `http.Header` printed with `%v`, and passed as a
// field - never reach an output.
func TestRedact_AuthorizationAnyForm(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{
			"headers map[Authorization:[Bearer abc123SECRET] Accept:[*/*]]",
			"headers map[Authorization:[[REDACTED]] Accept:[*/*]]",
		},
		{"Authorization: token ghp_SECRET999", authMasked},
		{`{"authorization":"Basic dXNlcjpwYXNz"}`, `{"authorization":"[REDACTED]"}`},
		{`{\"Authorization\":\"Bearer x.y\"}`, `{\"Authorization\":\"[REDACTED]\"}`},
		{"Proxy-Authorization: Digest u=1, next=2", "Proxy-Authorization: [REDACTED], next=2"},
		{"authorization=sometoken", "authorization=[REDACTED]"},
		// Review round 2 (R2): the rest of the line is kept.
		{
			"request failed Authorization: Bearer abc status=500 path=/api/users user_id=42",
			"request failed Authorization: [REDACTED] status=500 path=/api/users user_id=42",
		},
		{"authorization=sometoken status=500 path=/api", "authorization=[REDACTED] status=500 path=/api"},
		{"GET /x Authorization: Basic dXNlcjpwYXNz took 30ms", "GET /x Authorization: [REDACTED] took 30ms"},
		{"Authorization: Custom s3cret done", "Authorization: [REDACTED] done"},
		{"Authorization: abc123 status=500", "Authorization: [REDACTED] status=500"},
		{"Authorization: Bearer", authMasked},
		{"Authorization: Basic dXNlcjpwYXNz==", authMasked},
	}

	for _, tt := range tests {
		if got := redactContent(t, tt.in); got != tt.want {
			t.Errorf("%q: got %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestRedact_FieldsHTTPHeaderAndSlices(t *testing.T) {
	header := http.Header{
		"Authorization": []string{"Bearer abc123SECRET"},
		"Accept":        []string{"*/*"},
	}

	m := message.New(level.Info, "x")
	m.SetFields(fields.Fields{
		"headers": header,
		"notes":   []string{"ok", "Bearer zzz"},
		"raw":     []byte("Bearer keep-bytes"),
		"nothing": nil,
	})

	if err := processor.Redact().Run(m); err != nil {
		t.Fatal(err)
	}

	got := m.GetFields()

	h, ok := got["headers"].(map[string]interface{})
	if !ok || h["Authorization"] != redacted {
		t.Fatalf("headers = %#v", got["headers"])
	}

	if a, _ := h["Accept"].([]interface{}); len(a) != 1 || a[0] != "*/*" {
		t.Errorf("Accept = %#v", h["Accept"])
	}

	if n, _ := got["notes"].([]interface{}); len(n) != 2 || n[0] != "ok" || n[1] != noteMasked {
		t.Errorf("notes = %#v", got["notes"])
	}

	if _, isBytes := got["raw"].([]byte); !isBytes || got["nothing"] != nil {
		t.Errorf("raw/nothing changed: %#v / %#v", got["raw"], got["nothing"])
	}

	if header.Get("Authorization") != "Bearer abc123SECRET" {
		t.Errorf("caller header mutated: %v", header)
	}
}
