// Copyright 2021 The sypl Authors. All rights reserved.
// Use of this source code is governed by a MIT
// license that can be found in the LICENSE file.

package processor

import (
	"reflect"
	"regexp"
	"strings"

	"github.com/thalesfsp/sypl/v2/fields"
	"github.com/thalesfsp/sypl/v2/message"
)

// DefaultRedactReplacement is the text a redacted secret is replaced with.
const DefaultRedactReplacement = "[REDACTED]"

// redactBuiltinKeys are the sensitive key names, as regexp alternatives.
// Any key ending in `_token`, `_secret`, `_password`, or `_key` is also
// sensitive.
var redactBuiltinKeys = []string{
	"password", "passwd", "pwd", "secret", "token",
	"api[_-]?key", "access[_-]?key", "secret[_-]?key", "private[_-]?key",
	"client[_-]?secret", "cookie", "session",
	`[\w-]*_(?:token|secret|password|key)`,
}

// redactAuthKeys are the HTTP authorization header names. Their credential
// is masked - whatever the scheme (`Bearer`, `token`, `Basic`, ...).
var redactAuthKeys = []string{"authorization", "proxy-authorization"}

// redactAuthSchemes are well-known authorization schemes: the token after
// one of them is always part of the credential.
var redactAuthSchemes = map[string]struct{}{
	"bearer": {}, "basic": {}, "token": {}, "digest": {}, "negotiate": {},
	"ntlm": {}, "dpop": {}, "apikey": {}, "key": {}, "sso-key": {},
	"aws4-hmac-sha256": {}, "hoba": {}, "mutual": {}, "gnap": {},
}

var (
	// redactAuthRe matches an authorization header name, and its separator
	// - e.g.: `Authorization: `, `"authorization":"`, and `Authorization:[`
	// (Go's `http.Header` printed with `%v`). `redactAuth` masks the value.
	redactAuthRe = regexp.MustCompile(`(?i)\b(?:` + strings.Join(redactAuthKeys, "|") +
		`)\\?["']?[ \t]*([=:])[ \t]*\\?["']?\[?`)

	// redactAuthTokenRe matches one value token - up to whitespace, or a
	// delimiter.
	redactAuthTokenRe = regexp.MustCompile(`^[^\s,;\]"'}\\]+`)

	// redactAuthSchemeRe matches a token shaped like an auth scheme.
	redactAuthSchemeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]*$`)

	// redactAuthKVRe matches a token shaped like the next `key=value`, or
	// `key:value` pair - which isn't part of the credential.
	redactAuthKVRe = regexp.MustCompile(`^[A-Za-z_][\w.-]*[=:][^=]`)

	// redactSchemeRe matches `Bearer <token>`, and `Basic <b64>`.
	redactSchemeRe = regexp.MustCompile(`(?i)\b(bearer|basic)[ \t]+[A-Za-z0-9\-._~+/]+=*`)

	// redactJWTRe matches a JWT: three base64url segments, starting with
	// the `{"` header encoding (`eyJ`).
	redactJWTRe = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)
)

// redactConfig is the `Redact` optional configuration.
type redactConfig struct {
	keys        []string
	patterns    []*regexp.Regexp
	replacement string
}

// RedactOption allows to specify optional `Redact` configuration.
type RedactOption func(*redactConfig)

// RedactWithPatterns adds patterns - e.g.: health record numbers - whose
// every full match is replaced. Applies to the message, and to string fields.
func RedactWithPatterns(patterns ...*regexp.Regexp) RedactOption {
	return func(c *redactConfig) {
		c.patterns = append(c.patterns, patterns...)
	}
}

// RedactWithKeys adds sensitive key names (matched literally, and
// case-insensitively) to the built-in ones.
func RedactWithKeys(keys ...string) RedactOption {
	return func(c *redactConfig) {
		c.keys = append(c.keys, keys...)
	}
}

// RedactWithReplacement sets the replacement text. Defaults to
// `DefaultRedactReplacement`.
func RedactWithReplacement(replacement string) RedactOption {
	return func(c *redactConfig) {
		c.replacement = replacement
	}
}

// redactor holds the compiled rules. It's immutable after construction, thus
// safe for concurrent use.
type redactor struct {
	// keyRe matches a sensitive key exactly - used for field names.
	keyRe *regexp.Regexp

	// kvRe matches `key=value`, `key: value`, `"key":"value"`, and
	// `key="value with spaces"`. Value is in one of the groups 2-5.
	kvRe *regexp.Regexp

	// schemeTemplate is the `redactSchemeRe` expansion template.
	schemeTemplate string

	patterns    []*regexp.Regexp
	replacement string
}

// redactString masks every secret in `s`.
func (r *redactor) redactString(s string) string {
	s = r.redactAuth(s)
	s = r.redactKV(s)
	s = redactSchemeRe.ReplaceAllString(s, r.schemeTemplate)
	s = redactJWTRe.ReplaceAllLiteralString(s, r.replacement)

	for _, p := range r.patterns {
		s = p.ReplaceAllLiteralString(s, r.replacement)
	}

	return s
}

// redactAuth masks the credential of every authorization header: its first
// value token, plus the next one when the first is a scheme - a well-known
// one, or (after `:`) any scheme-shaped word not followed by the next
// `key=value` pair. The rest of the line - e.g.: `status=500` - is kept.
func (r *redactor) redactAuth(s string) string {
	matches := redactAuthRe.FindAllStringSubmatchIndex(s, -1)
	if matches == nil {
		return s
	}

	var b strings.Builder

	last := 0

	for _, m := range matches {
		start := m[1]
		if start < last {
			continue
		}

		end := start + len(redactAuthTokenRe.FindString(s[start:]))
		if end == start {
			continue
		}

		first := s[start:end]

		if redactAuthSchemeRe.MatchString(first) {
			rest := strings.TrimLeft(s[end:], " \t")
			next := redactAuthTokenRe.FindString(rest)

			_, known := redactAuthSchemes[strings.ToLower(first)]
			colon := s[m[2]:m[3]] == ":"

			if next != "" && rest != s[end:] && (known || (colon && !redactAuthKVRe.MatchString(next))) {
				end = len(s) - len(rest) + len(next)
			}
		}

		b.WriteString(s[last:start])
		b.WriteString(r.replacement)

		last = end
	}

	b.WriteString(s[last:])

	return b.String()
}

// redactKV masks the value of every sensitive key/value pair, keeping the
// key, separator, and quotes.
func (r *redactor) redactKV(s string) string {
	matches := r.kvRe.FindAllStringSubmatchIndex(s, -1)
	if matches == nil {
		return s
	}

	var b strings.Builder

	last := 0

	for _, m := range matches {
		// Find which value group (2-5) matched.
		for g := 2; g <= 5; g++ {
			start, end := m[2*g], m[2*g+1]
			if start < 0 {
				continue
			}

			b.WriteString(s[last:start])
			b.WriteString(r.replacement)

			last = end

			break
		}
	}

	b.WriteString(s[last:])

	return b.String()
}

// redactValue masks a field value.
func (r *redactor) redactValue(v interface{}) interface{} {
	switch t := v.(type) {
	case string:
		return r.redactString(t)
	case fields.Fields:
		return fields.Fields(r.redactMap(t))
	case map[string]interface{}:
		return r.redactMap(t)
	case nil:
		return nil
	default:
		return r.redactReflect(reflect.ValueOf(v))
	}
}

// redactReflect masks maps with string keys - e.g.: `http.Header` - and
// slices of any other type, returning a masked copy, or `v` itself when it's
// neither.
func (r *redactor) redactReflect(v reflect.Value) interface{} {
	switch v.Kind() { //nolint:exhaustive
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return v.Interface()
		}

		dst := make(map[string]interface{}, v.Len())

		iter := v.MapRange()
		for iter.Next() {
			dst[iter.Key().String()] = iter.Value().Interface()
		}

		return r.redactMap(dst)
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return v.Interface() // []byte: left as is.
		}

		dst := make([]interface{}, v.Len())

		for i := range dst {
			dst[i] = r.redactValue(v.Index(i).Interface())
		}

		return dst
	default:
		return v.Interface()
	}
}

// redactMap returns a masked copy of `src` - never mutating it.
func (r *redactor) redactMap(src map[string]interface{}) map[string]interface{} {
	dst := make(map[string]interface{}, len(src))

	for k, v := range src {
		if r.keyRe.MatchString(k) {
			dst[k] = r.replacement

			continue
		}

		dst[k] = r.redactValue(v)
	}

	return dst
}

// Redact masks secrets in the message content, and fields, before any output
// formats, or writes it - thus every output (Console, File, ES, ...) benefits.
//
// Built-in rules (case-insensitive):
//   - `Bearer <token>`, and `Basic <b64>`: keeps the scheme, masks the
//     credential.
//   - JWTs (`eyJ...` three base64url segments).
//   - Values of sensitive keys - `password`, `passwd`, `pwd`, `secret`,
//     `token`, `api_key`, `access_key`, `secret_key`, `private_key`,
//     `client_secret`, `authorization`, `cookie`, `session`, and any key
//     ending in `_token`, `_secret`, `_password`, or `_key` - in the forms
//     `key=value`, `key: value`, `"key":"value"`, and `key="a b"`. Keys
//     match on word boundaries: `monkey=banana` is untouched.
//   - `Authorization`, and `Proxy-Authorization` headers: the credential,
//     whatever the scheme - e.g.: `Authorization: token x`, and Go's
//     `http.Header` printed with `%v` (`Authorization:[Bearer x]`) - keeping
//     the rest of the line (`status=500 path=/x`).
//   - Fields: a sensitive key's value is replaced regardless of type; string
//     values - also inside nested maps, `http.Header`, and slices - go through
//     the rules above.
//
// Use `RedactWithPatterns`, and `RedactWithKeys` for project-specific data -
// e.g.: health data. The caller's fields map is never mutated.
//
// NOTE: Like every processor, Redact does not run on messages flagged with
// `flag.Skip`, `flag.SkipAndForce`, or `flag.SkipAndMute`, nor when the
// message names processors that do not include "Redact".
func Redact(opts ...RedactOption) IProcessor {
	cfg := &redactConfig{replacement: DefaultRedactReplacement}

	for _, opt := range opts {
		opt(cfg)
	}

	keys := append([]string{}, redactBuiltinKeys...)
	for _, k := range cfg.keys {
		keys = append(keys, regexp.QuoteMeta(k))
	}

	// The key/value rule leaves authorization headers to `redactAuthRe`.
	alt := strings.Join(keys, "|")
	fieldAlt := strings.Join(append(keys, redactAuthKeys...), "|")

	r := &redactor{
		keyRe: regexp.MustCompile(`(?i)^(?:` + fieldAlt + `)$`),
		kvRe: regexp.MustCompile(
			`(?i)\b(` + alt + `)\\?["']?[ \t]*[=:][ \t]*` +
				`(?:` +
				`\\"(.*?)\\"` + // JSON-escaped quoted value.
				`|"((?:[^"\\]|\\.)*)"` + // Double-quoted value.
				`|'([^']*)'` + // Single-quoted value.
				`|((?:(?:bearer|basic)[ \t]+)?[^\s,;&"'}\]]+)` + // Bare value.
				`)`,
		),
		schemeTemplate: "${1} " + strings.ReplaceAll(cfg.replacement, "$", "$$"),
		patterns:       cfg.patterns,
		replacement:    cfg.replacement,
	}

	return New("Redact", func(m message.IMessage) error {
		m.GetContent().SetProcessed(r.redactString(m.GetContent().GetProcessed()))

		if f := m.GetFields(); len(f) != 0 {
			m.SetFields(r.redactMap(f))
		}

		return nil
	})
}
