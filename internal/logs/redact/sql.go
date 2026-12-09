package redact

import (
	"regexp"
	"strings"
)

// sensitiveSQL finds the words that make the literals of SQL text worth hiding.
var sensitiveSQL = regexp.MustCompile(`(?i)password|passwd|secret|api_key|apikey|token|credential|access_key|subscription|dblink|user(?:\s|/\*(?s:.*?)\*/|--[^\n]*\n)+mapping`)

// dollarQuote matches the opening or closing mark of a dollar-quoted string.
var dollarQuote = regexp.MustCompile(`^\$(?:[A-Za-z_\x{80}-\x{10FFFF}][A-Za-z0-9_\x{80}-\x{10FFFF}]*)?\$`)

var anyDollarQuote = regexp.MustCompile(dollarQuote.String()[1:])

const maskedLiteral = "'" + mask + "'"

// literals replaces every string literal of s with 'REDACTED': plain, escape and dollar-quoted,
// and one that is not terminated up to the end. Comments and quoted identifiers are read as such,
// so that a quote inside one cannot shift where the literals are thought to be; one that holds a
// quote is removed too, because error messages quote statement text that way.
func literals(s string) string {
	var b strings.Builder
	done := 0 // s[:done] is in b
	var last string
	replace := func(from, to int, with string) {
		// Two literals with nothing between them become one: their quotes would read as a
		// doubled quote.
		if !(from == done && with == maskedLiteral && last == maskedLiteral) {
			b.WriteString(s[done:from])
			b.WriteString(with)
		}
		done, last = to, with
	}
	for i := 0; i < len(s); {
		c := s[i]
		var next byte
		if i+1 < len(s) {
			next = s[i+1]
		}
		switch {
		case c == '\'':
			end := closeQuote(s, i+1, false)
			replace(i, end, maskedLiteral)
			i = end
		case (c == 'e' || c == 'E') && next == '\'' && (i == 0 || !identByte(s[i-1])):
			end := closeQuote(s, i+2, true)
			replace(i, end, maskedLiteral)
			i = end
		case c == '"':
			j := strings.IndexByte(s[i+1:], '"')
			if j < 0 {
				i++ // a lone mark in prose
				continue
			}
			end := i + j + 2
			if hides(s[i+1 : end-1]) {
				replace(i, end, `"`+mask+`"`)
			}
			i = end
		case c == '-' && next == '-':
			end := len(s)
			if j := strings.IndexByte(s[i:], '\n'); j >= 0 {
				end = i + j
			}
			if hides(s[i:end]) {
				replace(i, end, "-- "+mask)
			}
			i = end
		case c == '/' && next == '*':
			end := closeComment(s, i)
			if hides(s[i:end]) {
				replace(i, end, "/* "+mask+" */")
			}
			i = end
		case c == '$' && (i == 0 || i == done || !identByte(s[i-1])):
			mark := dollarQuote.FindString(s[i:])
			if mark == "" {
				i++
				continue
			}
			end := len(s)
			if j := strings.Index(s[i+len(mark):], mark); j >= 0 {
				end = i + 2*len(mark) + j
			}
			replace(i, end, maskedLiteral)
			i = end
		default:
			i++
		}
	}
	if done == 0 && b.Len() == 0 {
		return s
	}
	b.WriteString(s[done:])
	return b.String()
}

// closeQuote returns the index after the quote that ends the literal whose body starts at i, or
// len(s). A doubled quote is part of the literal; so, with escapes (E strings), is one after a backslash.
func closeQuote(s string, i int, escapes bool) int {
	for ; i < len(s); i++ {
		switch {
		case escapes && s[i] == '\\':
			i++
		case s[i] == '\'':
			if i+1 < len(s) && s[i+1] == '\'' {
				i++
				continue
			}
			return i + 1
		}
	}
	return len(s)
}

// closeComment returns the index after the block comment that starts at i, or len(s). Block
// comments nest.
func closeComment(s string, i int) int {
	depth := 0
	for ; i+1 < len(s); i++ {
		switch s[i : i+2] {
		case "/*":
			depth++
			i++
		case "*/":
			depth--
			i++
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(s)
}

func hides(s string) bool {
	return strings.IndexByte(s, '\'') >= 0 || (strings.IndexByte(s, '$') >= 0 && anyDollarQuote.MatchString(s))
}

func identByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}
