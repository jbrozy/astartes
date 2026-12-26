package model

import (
	"strings"
	"unicode/utf8"
)

// Truncate shortens s to at most n bytes plus "…". It never splits a UTF-8
// sequence and does not stack ellipses when s was already truncated.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	n = max(n, 0)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimSuffix(s[:n], "…") + "…"
}
