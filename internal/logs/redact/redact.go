// Package redact removes secrets from log text. It is best effort: a secret in a shape nothing
// here knows, or split by journald across two entries, survives.
//
// String, SQL and Record work by shape and run before a record is stored; Exact replaces the
// values one project is known to have and runs when a record is read. Redacting a second time
// changes nothing: the store redacts again what the writers already did.
package redact

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"regexp"
	"strings"

	"github.com/supavise/supavise/internal/logs"
)

// mask stands in for what was removed.
const mask = "REDACTED"

// queryMode says which values of a URL's query and fragment are removed.
type queryMode int

const (
	// sensitiveValues removes the values of names that hold secrets: rest, graphql and storage,
	// whose other values are filters and options.
	sensitiveValues queryMode = iota
	// allValues keeps the names only: auth, realtime, functions and services not known here.
	allValues
)

// String redacts the secrets recognizable by their shape in s.
func String(s string) string { return text(s, sensitiveValues) }

// SQL redacts SQL-bearing text: when it speaks of something secret, every string literal goes,
// and the patterns of String apply either way.
func SQL(s string) string {
	if sensitiveSQL.MatchString(s) {
		s = literals(s)
	}
	return String(s)
}

// sqlFields are the attributes of a Postgres entry that can carry statement text or values.
var sqlFields = []string{"parsed.query", "parsed.internal_query", "parsed.context", "parsed.detail", "parsed.hint"}

// Record redacts a record before it is stored. It changes r and its attribute map in place.
//
// A Postgres entry is judged as a whole: if any of its text speaks of something secret, the
// string literals of all of it are removed, so that a DETAIL listing the parameters of a statement
// goes with it. A message that is one JSON object (Auth, Storage, the pooler) is redacted value by
// value and written again, so that it stays JSON.
func Record(r *logs.Record) {
	if r == nil {
		return
	}
	if r.Stream == logs.Postgres {
		hit := sensitiveSQL.MatchString(r.Message)
		for _, k := range sqlFields {
			hit = hit || sensitiveSQL.MatchString(r.Attrs[k])
		}
		if hit {
			r.Message = literals(r.Message)
			for _, k := range sqlFields {
				if v, ok := r.Attrs[k]; ok {
					r.Attrs[k] = literals(v)
				}
			}
		}
	}
	mode := modeOf(r)
	out, ok := "", false
	if r.Stream != logs.Postgres {
		out, ok = jsonObject(r.Message, mode)
	}
	if !ok {
		out = text(r.Message, mode)
	}
	r.Message = out
	for k, v := range r.Attrs {
		var out string
		switch k {
		case "request.search":
			bare, had := strings.CutPrefix(v, "?")
			out = query(bare, mode)
			if had {
				out = "?" + out
			}
			out = text(out, sensitiveValues) // shapes only: the query has been judged by mode
		case "request.path", "request.pathname", "request.url", "req.url":
			if i := strings.IndexAny(v, "?#"); i >= 0 {
				out = text(text(v[:i], mode)+v[i:i+1]+query(v[i+1:], mode), sensitiveValues)
			} else {
				out = text(v, mode)
			}
		default:
			out = text(v, mode)
		}
		if out != v {
			r.Attrs[k] = out
		}
	}
}

// modeOf picks the query rule of the service a record is about.
func modeOf(r *logs.Record) queryMode {
	switch r.Stream {
	case logs.Auth, logs.Realtime, logs.FunctionEdge:
		return allValues
	case logs.Edge:
		p := r.Attrs["request.path"]
		if p == "" {
			return sensitiveValues // a notice of the writer, not a request
		}
		for _, s := range []string{"/rest/v1", "/graphql/v1", "/storage/v1"} {
			if rest, ok := strings.CutPrefix(p, s); ok && (rest == "" || rest[0] == '/' || rest[0] == '?') {
				return sensitiveValues
			}
		}
		return allValues
	}
	return sensitiveValues
}

// jsonObject redacts the strings of s, keys and values, when s is exactly one JSON object. An object
// with nothing to remove is returned as it was written; one that is written again keeps only the
// last of a repeated key.
func jsonObject(s string, mode queryMode) (string, bool) {
	if !strings.HasPrefix(s, "{") {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		return "", false
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", false
	}
	if !secretToken(s, mode) {
		return s, true
	}
	var walk func(any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case string:
			return text(t, mode)
		case map[string]any:
			out := make(map[string]any, len(t))
			for k, e := range t {
				out[text(k, mode)] = walk(e)
			}
			return out
		case []any:
			for i, e := range t {
				t[i] = walk(e)
			}
		}
		return x
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(walk(v)); err != nil {
		return "", false
	}
	return strings.TrimSuffix(b.String(), "\n"), true
}

// secretToken reports whether a string of the JSON text s has something to remove. It reads the
// text and not the decoded object, which has lost all but the last value of a repeated key while s
// still holds them (pino repeats keys).
func secretToken(s string, mode queryMode) bool {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	for {
		t, err := dec.Token()
		if err != nil {
			return false // the end: the caller has decoded all of s
		}
		if v, ok := t.(string); ok && text(v, mode) != v {
			return true
		}
	}
}

// The shapes of secrets. No value class takes a backslash or a double quote where the text can be
// JSON, so that a replacement does not break it.
var (
	archiveDetail  = regexp.MustCompile(`(?s)(The failed archive command was: ).+`)
	recoveryCmd    = regexp.MustCompile(`(?s)((?:restore|archive_cleanup|recovery_end)(?:_command| command) )".*"`)
	userinfo       = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s?#"'<>\\]*@`)
	passwordQuoted = regexp.MustCompile(`(?i)((?:password|passwd)\s*=\s*)'(?:\\.|[^'\\])*'?`)
	passwordPlain  = regexp.MustCompile(`(?i)((?:password|passwd)=)[^\s'"&\\]+`)
	// In a connection string, where a space or a quote comes before the name, "&" is part of the
	// password; in a URL's query it ends the value.
	passwordConn = regexp.MustCompile(`(?i)([\s'"](?:pg)?(?:password|passwd)=)[^\s'"\\]+`)
	scram        = regexp.MustCompile(`(?i)SCRAM-SHA-(?:1|256)\$[0-9]+:[A-Za-z0-9+/=:$]*`)
	md5Verifier  = regexp.MustCompile(`\bmd5[0-9a-fA-F]{32}\b`)
	// A JWT, a JWE, or the first two parts of a JWT whose signature was lost.
	jwt       = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{5,}(?:\.[A-Za-z0-9_-]*){2,4}|eyJ[A-Za-z0-9_-]{5,}\.eyJ[A-Za-z0-9_-]+`)
	apiKey    = regexp.MustCompile(`(sb_(?:secret|publishable)_)[A-Za-z0-9_-]+`)
	token     = regexp.MustCompile(`(sbp_)[A-Za-z0-9_-]{8,}`)
	bearer    = regexp.MustCompile(`(?i)(bearer(?:\s+|%20|\+))[A-Za-z0-9._~+/=%-]{8,}`)
	queryPair = regexp.MustCompile(`([?&#])([^=&#?\s"'<>\\/]{1,128})=([^&#\s"\\]+)`)
)

// text applies every pattern to s. Each is tried only when something it needs is in s: most log
// text has none of it.
func text(s string, mode queryMode) string {
	if s == "" {
		return s
	}
	low := strings.ToLower(s)
	has := func(sub string) bool { return strings.Contains(low, sub) }
	if has("archive command was") {
		s = archiveDetail.ReplaceAllString(s, "${1}"+mask)
	}
	if has("command \"") {
		s = recoveryCmd.ReplaceAllString(s, `${1}"`+mask+`"`)
	}
	if has("://") {
		s = userinfo.ReplaceAllString(s, "${1}"+mask+"@")
	}
	if has("password") || has("passwd") {
		s = passwordQuoted.ReplaceAllString(s, "${1}'"+mask+"'")
		s = passwordConn.ReplaceAllString(s, "${1}"+mask)
		s = passwordPlain.ReplaceAllString(s, "${1}"+mask)
	}
	if has("scram-sha-") {
		s = scram.ReplaceAllString(s, mask)
	}
	if has("md5") {
		s = md5Verifier.ReplaceAllString(s, mask)
	}
	if has("eyj") {
		s = jwt.ReplaceAllString(s, mask)
	}
	if has("sb_") {
		s = apiKey.ReplaceAllString(s, "${1}"+mask)
	}
	if has("sbp_") {
		s = token.ReplaceAllString(s, "${1}"+mask)
	}
	if has("bearer") {
		s = bearer.ReplaceAllString(s, "${1}"+mask)
	}
	if has("=") && strings.ContainsAny(s, "?&#") {
		s = queryPair.ReplaceAllStringFunc(s, func(m string) string {
			p := queryPair.FindStringSubmatch(m)
			if mode == sensitiveValues && !sensitiveName(p[2]) {
				return m
			}
			return p[1] + p[2] + "=" + mask
		})
	}
	return s
}

// query redacts a query string (without its "?") or a fragment, pair by pair: unlike the pattern
// for free text it knows where each value ends.
func query(q string, mode queryMode) string {
	var b strings.Builder
	for {
		i := strings.IndexAny(q, "&#")
		pair := q
		if i >= 0 {
			pair = q[:i]
		}
		if name, value, ok := strings.Cut(pair, "="); ok && value != "" && (mode == allValues || sensitiveName(name)) {
			pair = name + "=" + mask
		}
		b.WriteString(pair)
		if i < 0 {
			return b.String()
		}
		b.WriteByte(q[i])
		q = q[i+1:]
	}
}

// sensitiveName reports whether a query parameter of this name holds a secret. The name is
// percent-decoded and its case ignored.
func sensitiveName(name string) bool {
	if i := strings.LastIndexByte(name, '?'); i >= 0 {
		name = name[i+1:] // the query inside a fragment
	}
	if d, err := url.QueryUnescape(name); err == nil {
		name = d
	}
	name = strings.ToLower(name)
	switch name {
	case "code", "key", "pass", "pwd", "sig":
		return true
	}
	for _, part := range []string{"token", "secret", "password", "passwd", "apikey", "api_key", "signature", "credential", "code_verifier"} {
		if strings.Contains(name, part) {
			return true
		}
	}
	return false
}
