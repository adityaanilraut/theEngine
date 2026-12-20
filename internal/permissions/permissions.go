// Package permissions decides whether a tool call may run.
package permissions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/adityaanilraut/theEngine/internal/tools"
)

// Request is the complete tool call awaiting approval.
type Request struct {
	Tool      string
	Preview   string
	Question  string
	Arguments json.RawMessage
}

// ApprovalScope mirrors the key used by Authorize for session approvals.
func (r Request) ApprovalScope() string {
	if r.Tool == "bash" {
		return "this exact command and arguments"
	}
	return "all " + r.Tool + " calls"
}

// CommandPreview shows the shell text without JSON escapes. Keep all other
// options visible, including cwd and background execution.
func (r Request) CommandPreview() string {
	if r.Tool != "bash" {
		return ""
	}
	var args map[string]json.RawMessage
	var command string
	if json.Unmarshal(r.Arguments, &args) != nil || json.Unmarshal(args["command"], &command) != nil || command == "" {
		return ""
	}
	delete(args, "command")
	if len(args) > 0 {
		options, _ := json.Marshal(args)
		command += "\n" + string(options)
	}
	return "$ " + command
}

// Details keeps every argument visible, including whitespace within strings.
func (r Request) Details() string {
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, r.Arguments, "", "  "); err != nil {
		return fmt.Sprintf("%q", string(r.Arguments))
	}
	if r.Preview != "" {
		return r.Preview + "\n\n" + pretty.String()
	}
	return pretty.String()
}

// Permission modes.
const (
	Ask      = "ask"      // read-only tools run freely, others need approval
	Allow    = "allow"    // everything runs
	ReadOnly = "readonly" // only read-only tools run
)

// Permissions holds the mode plus allow/deny rules. Rules look like
// "write_file" or "bash:git *" (tool name, optionally ":" and a wildcard
// pattern matched against the call's main argument). Deny rules win.
type Permissions struct {
	Mode  string
	Allow []string
	Deny  []string
	Ask   func(ctx context.Context, request Request) (string, error) // nil: cannot ask

	mu     sync.Mutex // serializes prompts from parallel tool calls
	always map[string]bool
}

func (p *Permissions) Authorize(ctx context.Context, call *tools.PreparedCall, run string) error {
	t, detail := call.Tool, call.Target
	if matchRule(p.Deny, t, detail) || (call.Resolved != "" && matchRule(p.Deny, t, call.Resolved)) {
		return errors.New("permission denied by rule")
	}
	if t.ReadOnly {
		return nil
	}
	if p.Mode == ReadOnly {
		return errors.New("permission denied: read-only mode")
	}
	if err := call.Stage(run); err != nil {
		return err
	}
	if p.Mode == Allow || (matchRule(p.Allow, t, detail) && (call.Resolved == "" || matchRule(p.Allow, t, call.Resolved))) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	key := t.Name
	if t.Name == "bash" {
		key += "\x00" + string(call.Args)
	}
	if p.always[key] {
		return nil
	}
	if p.Ask == nil {
		return errors.New("permission denied: this tool needs approval (run with -yes or add an allow rule)")
	}
	answer, err := p.Ask(ctx, Request{Tool: t.Name, Arguments: bytes.Clone(call.Args), Preview: call.Preview})
	if err != nil {
		return err
	}
	switch a := strings.TrimSpace(answer); strings.ToLower(a) {
	case "y", "yes":
		return nil
	case "a", "always":
		if p.always == nil {
			p.always = map[string]bool{}
		}
		p.always[key] = true
		return nil
	case "", "n", "no":
		return errors.New("permission denied by user")
	default:
		return fmt.Errorf("permission denied by user, who said: %s", strings.TrimPrefix(a, "feedback: "))
	}
}

// BlocksTool only evaluates unconditional rules. Scoped rules still need
// the validated arguments at execution time.
func (p *Permissions) BlocksTool(t *tools.Tool) bool {
	if p == nil {
		return false
	}
	for _, rule := range p.Deny {
		name, pattern, scoped := strings.Cut(rule, ":")
		if (!scoped || strings.TrimSpace(pattern) == "*") && matchesTool(name, t) {
			return true
		}
	}
	return false
}

func matchesTool(pattern string, t *tools.Tool) bool {
	pattern = strings.TrimSpace(pattern)
	return wildcard(pattern, t.Name) || (t.LegacyName != "" && wildcard(pattern, t.LegacyName))
}

func matchRule(rules []string, t *tools.Tool, detail string) bool {
	detail = strings.TrimSpace(detail)
	for _, r := range rules {
		tool, pattern, hasPattern := strings.Cut(r, ":")
		if matchesTool(tool, t) && (!hasPattern || wildcard(strings.TrimSpace(pattern), detail)) {
			return true
		}
	}
	return false
}

// wildcard matches s against a pattern where * matches any text.
func wildcard(pattern, s string) bool {
	if !strings.Contains(pattern, "*") {
		return pattern == s
	}
	re := "(?s)^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$"
	ok, _ := regexp.MatchString(re, s)
	return ok
}

// Prompt serializes non-approval questions with approval requests.
func (p *Permissions) Prompt(ctx context.Context, request Request) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if p.Ask == nil {
		return "", errors.New("interactive input unavailable")
	}
	return p.Ask(ctx, request)
}
