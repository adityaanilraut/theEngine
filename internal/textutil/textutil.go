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

// FormatUSD keeps extra precision for costs below one cent.
func FormatUSD(v float64) string {
	if v > 0 && v < 0.01 {
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

// ContextBar returns separate segments so terminal clients can color them.
func ContextBar(tokens, size, width int) (string, string) {
	if size <= 0 || width <= 0 {
		return "", ""
	}
	pct := min(100, max(0, tokens*100/size))
	filled := (pct*width + 50) / 100
	if tokens > 0 {
		filled = max(1, filled)
	}
	return strings.Repeat("█", filled), strings.Repeat("░", width-filled)
}
