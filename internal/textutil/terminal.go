package textutil

import (
	"strings"
	"unicode"
)

var terminalWhitespace = strings.NewReplacer("\r\n", "\n", "\t", "    ")

// TerminalText keeps terminal control characters out of transcript and viewer
// data while keeping indentation and line breaks.
func TerminalText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case unicode.IsControl(r):
			return '�'
		default:
			return r
		}
	}, terminalWhitespace.Replace(s))
}
