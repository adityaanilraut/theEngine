package agent

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

type readRange struct {
	Path          string
	Offset, Limit int
}

func readRequest(fn llm.FunctionCall) (readRange, bool) {
	var r readRange
	if tools.CanonicalName(fn.Name) != "read" || json.Unmarshal([]byte(fn.Arguments), &r) != nil || r.Path == "" {
		return r, false
	}
	r.Offset = max(1, r.Offset)
	if r.Limit <= 0 {
		r.Limit = 2000
	}
	return r, true
}

// compactReads works only on the compactor's private view. Rewriting an old
// result during normal execution would invalidate every cached token after it.
// Walk backwards so a later successful read of the same range or native edit
// can supersede earlier text. Leave the latest tool exchange untouched.
func compactReads(history []llm.Message, latest int) []llm.Message {
	view := slices.Clone(history)
	fresh := make(map[readRange]bool)
	changed := make(map[string]bool)
	for i, m := range slices.Backward(history) {
		for j, call := range slices.Backward(m.ToolCalls) {
			idx := i + 1 + j
			if idx >= len(history) {
				continue
			}
			result := history[idx]
			if result.Role != "tool" || result.ToolCallID != call.ID {
				continue
			}
			out := result.Content
			switch tools.CanonicalName(call.Function.Name) {
			case "edit", "write":
				// Only positive native acknowledgements count. In particular,
				// interrupted, denied and unpaired calls are not evidence.
				if !strings.HasPrefix(out, "edited ") && !strings.HasPrefix(out, "wrote ") {
					continue
				}
				var arg struct{ Path string }
				if json.Unmarshal([]byte(call.Function.Arguments), &arg) == nil && arg.Path != "" {
					changed[arg.Path] = true
				}
			case "read":
				if !strings.Contains(out, "\t") || strings.HasPrefix(out, "error:") {
					continue
				}
				r, ok := readRequest(call.Function)
				if !ok {
					continue
				}
				if i < latest && len(out) >= 1024 && (fresh[r] || changed[r.Path]) {
					view[idx].Content = "[Earlier read superseded by a later read or change to this file.]"
				}
				fresh[r] = true
			}
		}
	}
	return view
}
