package collect

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/supavise/supavise/internal/logs"
	"github.com/supavise/supavise/internal/secrets"
)

// verdict says what a parser made of a line.
type verdict int

const (
	// unrecognized: not the format the service is expected to write.
	unrecognized verdict = iota
	// ignored: the expected format, or known noise, with nothing to keep.
	ignored
	// accepted: a record.
	accepted
)

// parsed is one record as a parser read it, before it is attributed, redacted and written.
type parsed struct {
	// ref and identifier are set only for the shared services, from a decoded structured field;
	// a per-project unit names its project itself.
	ref, identifier string
	severity        string
	message         string
	attrs           map[string]string
}

// set adds an attribute that has a value.
func set(m map[string]string, k, v string) {
	if v != "" {
		m[k] = v
	}
}

// decodeObject decodes s when it is exactly one JSON object. Numbers stay as written.
func decodeObject(s string) (map[string]any, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "{") {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v map[string]any
	if dec.Decode(&v) != nil || v == nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return v, true
}

// ambiguous reports whether the object s has one of keys twice with different values. pino repeats
// keys; a repeated key that says which project the line is about, and says two things, attributes
// the line to neither.
func ambiguous(s string, keys ...string) bool {
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(s)))
	dec.UseNumber()
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return true
	}
	seen := map[string]string{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return true
		}
		k, ok := t.(string)
		if !ok {
			return true
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return true
		}
		for _, want := range keys {
			if k != want {
				continue
			}
			var norm any
			if json.Unmarshal(v, &norm) != nil {
				return true
			}
			now := encodeJSON(norm)
			if before, ok := seen[k]; ok && before != now {
				return true
			}
			seen[k] = now
		}
	}
	return false
}

// encodeJSON writes v without HTML escaping, so that what Studio parses and what the redaction
// patterns see has "&" and "<" as they are.
func encodeJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// scalar is a decoded JSON value as an attribute: strings as they are, numbers as written, and
// objects and arrays as JSON.
func scalar(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	}
	return encodeJSON(v)
}

func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func number(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

func statusSeverity(status int) string {
	switch {
	case status >= 500:
		return logs.Error
	case status >= 400:
		return logs.Warning
	}
	return logs.Info
}

// authAttrs are the fields of a GoTrue line that become attributes of the same name.
var authAttrs = []string{
	"msg", "status", "path", "method", "error", "error_code", "request_id", "duration",
	"grant_type", "component", "worker_type",
}

// parseAuth reads one line of GoTrue (logrus JSON). The message is the whole object, written again.
func parseAuth(line string) (parsed, verdict) {
	v, ok := decodeObject(line)
	if !ok {
		return parsed{}, unrecognized
	}
	level, ok := v["level"].(string)
	if _, hasMsg := v["msg"].(string); !ok || level == "" || !hasMsg {
		return parsed{}, unrecognized
	}
	level = strings.ToLower(level)
	p := parsed{severity: logs.Info, message: encodeJSON(v), attrs: map[string]string{"level": level}}
	switch level {
	case "trace", "debug":
		p.severity = logs.Debug
	case "warning", "warn":
		p.severity = logs.Warning
	case "error":
		p.severity = logs.Error
	case "fatal":
		p.severity = logs.Fatal
	case "panic":
		p.severity = logs.Panic
	}
	for _, k := range authAttrs {
		set(p.attrs, k, scalar(v[k]))
	}
	for k, e := range object(v["auth_event"]) {
		set(p.attrs, "auth_event."+k, scalar(e))
	}
	return p, accepted
}

var (
	// restAccess is PostgREST's Apache-style access line, up to the status: what follows is the
	// referer and the user agent, which are client text written unescaped.
	restAccess = regexp.MustCompile(`^\S+ - .*? \[\d{2}/[A-Z][a-z]{2}/\d{4}:\d{2}:\d{2}:\d{2} [+-]\d{4}\] "([A-Za-z-]+) (\S+) HTTP/[0-9.]+" (\d{3})(?: |$)`)
	// restMessage is a diagnostic: the time in the host's zone, then the text.
	restMessage = regexp.MustCompile(`(?s)^\d{2}/[A-Z][a-z]{2}/\d{4}:\d{2}:\d{2}:\d{2} [+-]\d{4}: (.*)$`)
	restFailure = regexp.MustCompile(`(?i)\b(fail\w*|error|fatal)\b`)
)

// parsePostgREST reads one line of PostgREST.
func parsePostgREST(line string) (parsed, verdict) {
	p := parsed{message: line, attrs: map[string]string{}}
	if m := restAccess.FindStringSubmatch(line); m != nil {
		status, _ := strconv.Atoi(m[3])
		p.severity = statusSeverity(status)
		path, search, found := strings.Cut(m[2], "?")
		set(p.attrs, "request.method", m[1])
		set(p.attrs, "request.path", path)
		if found {
			set(p.attrs, "request.search", "?"+search)
		}
		set(p.attrs, "response.status_code", m[3])
		return p, accepted
	}
	m := restMessage.FindStringSubmatch(line)
	if m == nil {
		return parsed{}, unrecognized
	}
	p.severity = logs.Log
	if v, ok := decodeObject(m[1]); ok && v["code"] != nil && v["message"] != nil {
		p.severity = logs.Error
	} else if restFailure.MatchString(m[1]) {
		p.severity = logs.Error
	}
	return p, accepted
}

// parseStorage reads one line of Storage (pino JSON). Only the tenantId field says which project a
// line is about: never the URL, a header or the text of msg.
func parseStorage(line string) (parsed, verdict) {
	v, ok := decodeObject(line)
	if !ok {
		return parsed{}, unrecognized
	}
	level, ok := number(v["level"])
	if _, hasTime := v["time"]; !ok || !hasTime {
		return parsed{}, unrecognized
	}
	ref, _ := v["tenantId"].(string)
	if !secrets.ValidRef(ref) || ambiguous(line, "tenantId", "project") {
		return parsed{}, ignored // the queue, the pool and the migrations name no project
	}
	if other, ok := v["project"]; ok && other != ref {
		return parsed{}, ignored
	}
	p := parsed{ref: ref, identifier: ref, severity: logs.Debug, attrs: map[string]string{}}
	switch {
	case level >= 60:
		p.severity = logs.Fatal
	case level >= 50:
		p.severity = logs.Error
	case level >= 40:
		p.severity = logs.Warning
	case level >= 30:
		p.severity = logs.Info
	}
	req, res, fail := object(v["req"]), object(v["res"]), object(v["error"])
	status, hasStatus := number(res["statusCode"])
	// A server error can hold the server's own paths and hosts, so its text is not kept. Without
	// a status, the level says whether this is one.
	server := status >= 500 || (!hasStatus && level >= 50)

	method, url, code := scalar(req["method"]), scalar(req["url"]), scalar(fail["errorCode"])
	set(p.attrs, "res.statusCode", scalar(res["statusCode"]))
	set(p.attrs, "req.method", method)
	set(p.attrs, "req.url", url)
	set(p.attrs, "responseTime", scalar(v["responseTime"]))
	set(p.attrs, "error.errorCode", code)
	if !server {
		set(p.attrs, "error.message", scalar(fail["message"]))
	}
	set(p.attrs, "reqId", scalar(v["reqId"]))
	set(p.attrs, "request_id", scalar(v["sbReqId"]))
	if op := object(v["operation"]); op != nil {
		set(p.attrs, "operation", scalar(op["type"]))
	} else {
		set(p.attrs, "operation", scalar(v["operation"]))
	}
	set(p.attrs, "role", scalar(v["role"]))

	if msg, _ := v["msg"].(string); !server && msg != "" {
		p.message = msg
		return p, accepted
	}
	var parts []string
	for _, s := range []string{method, url, scalar(res["statusCode"]), code} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	p.message = strings.Join(parts, " ")
	if p.message == "" {
		p.message = "storage: server error"
		if !server {
			p.message = "storage: request"
		}
	}
	return p, accepted
}

// poolerProject is the tenant of a pooler line: a project's ref, or a replica identifier.
var poolerProject = regexp.MustCompile(`^[a-z]{20}(-rr-[a-z0-9-]+)?$`)

// parseSupavisor reads one line of the pooler in its JSON format. Only the top-level project field
// says which project a line is about; the tenant name in it is what the client asked for, so the
// caller also requires a registered ref.
func parseSupavisor(line string) (parsed, verdict) {
	v, ok := decodeObject(line)
	if !ok {
		return parsed{}, unrecognized
	}
	meta := object(v["metadata"])
	var msg string
	for _, k := range []string{"event_message", "message", "msg"} {
		if msg = scalar(v[k]); msg != "" {
			break
		}
	}
	if msg == "" {
		return parsed{}, unrecognized
	}
	project, _ := v["project"].(string)
	if !poolerProject.MatchString(project) || ambiguous(line, "project") {
		return parsed{}, ignored
	}
	if other, ok := meta["project"]; ok && other != nil && other != project {
		return parsed{}, ignored
	}
	level := scalar(meta["level"])
	if level == "" {
		level = scalar(v["level"])
	}
	level = strings.ToLower(level)
	p := parsed{ref: project[:20], identifier: project, severity: logs.Info, message: msg, attrs: map[string]string{}}
	switch level {
	case "debug":
		p.severity = logs.Debug
	case "notice":
		p.severity = logs.Notice
	case "warn", "warning":
		p.severity = logs.Warning
	case "error":
		p.severity = logs.Error
	case "critical", "alert", "emergency":
		p.severity = logs.Fatal
	}
	set(p.attrs, "project", project)
	set(p.attrs, "level", level)
	set(p.attrs, "user", scalar(meta["user"]))
	set(p.attrs, "mode", scalar(meta["mode"]))
	return p, accepted
}

const (
	// jsonMax is the field cap of the store. An Auth message is JSON that Studio parses, so it is
	// shortened inside, before the store would cut the text and break it.
	jsonMax      = 16 << 10
	jsonValueMax = 2 << 10
)

// jsonCore is what is kept of an object that is too large even with its values shortened.
var jsonCore = []string{"time", "level", "msg", "status", "path", "method", "error", "error_code", "request_id"}

// fitJSON returns the JSON object s in at most jsonMax bytes, still an object. It runs after the
// redaction, so that no secret is cut in half before it was recognized.
func fitJSON(s string) string {
	if len(s) <= jsonMax {
		return s
	}
	v, ok := decodeObject(s)
	if !ok {
		return logs.Cut(s, jsonMax)
	}
	var shorten func(any) any
	shorten = func(x any) any {
		switch t := x.(type) {
		case string:
			return logs.Cut(t, jsonValueMax)
		case map[string]any:
			for k, e := range t {
				t[k] = shorten(e)
			}
		case []any:
			for i, e := range t {
				t[i] = shorten(e)
			}
		}
		return x
	}
	shorten(v)
	if out := encodeJSON(v); len(out) <= jsonMax {
		return out
	}
	core := map[string]any{"truncated": true}
	for _, k := range jsonCore {
		switch t := v[k].(type) {
		case string:
			core[k] = logs.Cut(t, jsonValueMax/2)
		case json.Number, bool:
			core[k] = t
		}
	}
	if out := encodeJSON(core); len(out) <= jsonMax {
		return out
	}
	return `{"truncated":true}`
}
