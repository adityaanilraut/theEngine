// Package textutil has small string helpers for tool output and log lines.
package textutil

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Truncate keeps the head and tail of s when it exceeds n bytes.
func Truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	half := n / 2
	return strings.ToValidUTF8(s[:half]+fmt.Sprintf("\n... [%d characters truncated] ...\n", len(s)-2*half)+s[len(s)-half:], "")
}

// Clip cuts s to at most n bytes on a rune boundary, adding an ellipsis.
func Clip(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// OneLine collapses whitespace and clips the result to n bytes.
func OneLine(s string, n int) string {
	return Clip(strings.Join(strings.Fields(s), " "), n)
}

// FormatTokens formats token counts compactly (e.g. 150, 1.5k, 46k, 1.2M).
func FormatTokens(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d", n)
	case n < 10000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	case n < 1000000:
		return fmt.Sprintf("%dk", (n+500)/1000)
	case n < 10000000:
		return fmt.Sprintf("%.1fM", float64(n)/1000000)
	default:
		return fmt.Sprintf("%dM", (n+500000)/1000000)
	}
}
