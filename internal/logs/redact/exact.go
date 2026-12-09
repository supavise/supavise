package redact

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/supavise/supavise/internal/logs"
)

const (
	// minExact is the length a value needs to be replaced. Replacing a short, user-chosen value
	// would let a caller who can put text into a log discover it by seeing what gets masked.
	minExact = 16
	// A value of at least minPrefixed also matches by its first prefixLen characters.
	minPrefixed = 32
	prefixLen   = 24
)

// Exact replaces the exact secret values of one project. It is safe for concurrent use.
type Exact struct {
	values   []string // longest first
	prefixes []string
}

// NewExact returns the replacer of these values. Values of fewer than 16 characters are left
// alone; those of 32 or more also match their first 24 characters.
//
// A JWT's first characters are the header every token of that algorithm shares, so a JWT is not
// matched by them: its signature, the secret part, is matched the way a value is.
func NewExact(values []string) *Exact {
	x := &Exact{}
	add := func(v string) {
		n := utf8.RuneCountInString(v)
		if n < minExact {
			return
		}
		x.values = append(x.values, v)
		// As it appears inside the JSON messages of the services, which may or may not escape
		// what HTML would need escaped.
		for _, html := range []bool{false, true} {
			var b bytes.Buffer
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(html)
			if enc.Encode(v) != nil {
				continue
			}
			if e := strings.TrimSuffix(b.String(), "\n"); len(e) >= 2 && e[1:len(e)-1] != v {
				x.values = append(x.values, e[1:len(e)-1])
			}
		}
	}
	prefix := func(v string) {
		if utf8.RuneCountInString(v) < minPrefixed {
			return
		}
		n := 0
		for i := range v {
			if n == prefixLen {
				x.prefixes = append(x.prefixes, v[:i])
				return
			}
			n++
		}
	}
	for _, v := range values {
		add(v)
		if parts := strings.Split(v, "."); len(parts) == 3 && strings.HasPrefix(v, "eyJ") {
			add(parts[2])
			prefix(parts[2])
			continue
		}
		prefix(v)
	}
	slices.SortFunc(x.values, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b)) })
	x.values = slices.Compact(x.values)
	slices.Sort(x.prefixes)
	x.prefixes = slices.Compact(x.prefixes)
	return x
}

// Record replaces the values in the message and the attributes of a record, in place.
func (x *Exact) Record(r *logs.Record) {
	if x == nil || r == nil || len(x.values) == 0 {
		return
	}
	r.Message = x.replace(r.Message)
	for k, v := range r.Attrs {
		if out := x.replace(v); out != v {
			r.Attrs[k] = out
		}
	}
}

func (x *Exact) replace(s string) string {
	if len(s) < minExact {
		return s
	}
	for _, v := range x.values {
		s = strings.ReplaceAll(s, v, mask)
	}
	for _, p := range x.prefixes {
		s = cutRuns(s, p)
	}
	return s
}

// cutRuns replaces each occurrence of the prefix p together with the run of token characters after
// it: removing only what agrees with the secret would tell a caller how much of a guess agreed. It
// copies s once, because anyone can fill a log line with the prefix of a public key.
func cutRuns(s, p string) string {
	i := strings.Index(s, p)
	if i < 0 {
		return s
	}
	var b strings.Builder
	for ; i >= 0; i = strings.Index(s, p) {
		b.WriteString(s[:i])
		b.WriteString(mask)
		end := i + len(p)
		for end < len(s) && tokenByte(s[end]) {
			end++
		}
		s = s[end:]
	}
	b.WriteString(s)
	return b.String()
}

// tokenByte reports whether c can be part of a key or a token, plain or percent-encoded.
func tokenByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
		strings.IndexByte("._~+/=%-", c) >= 0
}
