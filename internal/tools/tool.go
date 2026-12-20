// Package tools defines the Tool type shared by native tools, MCP tools and
// subagents, and implements the native tools.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
)

// MaxOutput is the maximum size of a tool result passed back to the model.
const MaxOutput = 30000

type updateKey struct{}

// WithUpdate returns a context carrying a progress callback that tools may use
// to emit live lines (such as streaming bash output or compact edit diffs).
func WithUpdate(ctx context.Context, fn func(string)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, updateKey{}, fn)
}

// EmitUpdate sends a progress line to the callback attached to ctx, if any.
func EmitUpdate(ctx context.Context, line string) {
	if fn, ok := ctx.Value(updateKey{}).(func(string)); ok && fn != nil {
		fn(line)
	}
}

// Tool is the single interface shared by native tools, MCP tools and subagents.
type Tool struct {
	Name        string
	LegacyName  string // accepted for existing sessions and permission rules
	Description string
	Params      any    // JSON Schema of the arguments object
	MainArgKey  string // argument key checked by permissions and shown in logs; empty falls back to MainArg heuristic
	ReadOnly    bool   // permission policy, separate from scheduling (see Prepare)
	Run         func(ctx context.Context, args json.RawMessage) (string, error)
	// Only per-agent copies of MCP tools can be deferred.
	deferred bool
}

func (t *Tool) Deferred() bool { return t.deferred }

// Matches accepts the canonical name and the alias retained for old sessions.
func (t *Tool) Matches(name string) bool {
	return t.Name == name || (name != "" && t.LegacyName == name)
}

// CanonicalName maps legacy file-tool names to their current canonical names.
func CanonicalName(name string) string {
	switch name {
	case "read_file":
		return "read"
	case "write_file":
		return "write"
	case "edit_file":
		return "edit"
	}
	return name
}

// Typed adapts a function taking a decoded argument struct to Tool.Run.
func Typed[T any](run func(context.Context, T) (string, error)) func(context.Context, json.RawMessage) (string, error) {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var in T
		if err := json.Unmarshal(raw, &in); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		return run(ctx, in)
	}
}

// Object builds a JSON Schema for an object with the given properties.
func Object(required []string, props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": append([]string{}, required...), "additionalProperties": false}
}

// Param builds a JSON Schema for a scalar property.
func Param(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

// MainArg returns the argument value used for permission rules and activity
// logs. When MainArgKey is "-", it returns "" (for tools that log their own
// structured output). When MainArgKey is set, only that key is inspected so
// unrelated fields cannot spoof rules or prompts.
func (t *Tool) MainArg(args json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(args, &m) != nil {
		return string(args)
	}
	return t.target(m, args)
}

func (t *Tool) target(m map[string]any, raw json.RawMessage) string {
	if t != nil && t.MainArgKey != "" {
		if t.MainArgKey == "-" {
			return ""
		}
		switch v := m[t.MainArgKey].(type) {
		case string:
			return v
		case json.Number:
			return "#" + v.String()
		case float64:
			return fmt.Sprintf("#%.0f", v)
		case nil:
			return ""
		}
		return string(raw)
	}
	for _, k := range []string{"command", "pattern", "path", "url", "name", "description", "prompt"} {
		if s, ok := m[k].(string); ok {
			return s
		}
	}
	return string(raw)
}

// Native returns the built-in file, search and shell tools backed by a fresh
// Jobs registry. Use NativeWithJobs when the caller needs to manage job shutdown.
func Native() []*Tool {
	return NativeWithJobs(NewJobs())
}

// NativeWithJobs returns the built-in tools sharing the given background Jobs registry.
func NativeWithJobs(jobs *Jobs) []*Tool {
	if jobs == nil {
		jobs = NewJobs()
	}
	read, edit, write := readFile("use list_dir instead"), editFile(), writeFile()
	read.Name, read.LegacyName = "read", read.Name
	edit.Name, edit.LegacyName = "edit", edit.Name
	write.Name, write.LegacyName = "write", write.Name
	return []*Tool{
		read, bash(jobs), edit, write, listDir(), globTool(), grepTool(),
		webFetch(), jobOutput(jobs), jobKill(jobs),
	}
}
