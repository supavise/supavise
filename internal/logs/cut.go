package logs

import "unicode/utf8"

// ellipsis marks a string Cut shortened.
const ellipsis = "…"

// Cut shortens s to at most n bytes. When it cuts, it also removes the trailing run of token
// characters [A-Za-z0-9._~+/=%-] and appends "…", so that no piece of a key or JWT survives a
// truncation: a piece would no longer match the pattern that redacts the whole. Every truncation
// of log text uses Cut. It never splits a rune; an n too small for the "…" gives "".
//
// A secret with other characters, such as a SCRAM verifier or a punctuated password, can still be
// cut in the middle: redact first, then cap.
func Cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	end := n - len(ellipsis)
	if end < 0 {
		return ""
	}
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	for end > 0 && tokenByte(s[end-1]) {
		end--
	}
	return s[:end] + ellipsis
}

// tokenByte reports whether c can be part of a key or a token, plain or percent-encoded.
func tokenByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '.', '_', '~', '+', '/', '=', '%', '-':
		return true
	}
	return false
}
