package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
)

// PreparedCall describes the validated call used by the scheduler, permission
// checks, and execution. MayWrite refers to effects on the workspace.
type PreparedCall struct {
	Tool       *Tool
	Args       json.RawMessage
	Target     string
	Concurrent bool
	MayWrite   bool
	Verify     bool
	Preview    string
	change     *Change
	workspace  *Workspace
	path       string
	Resolved   string
	Versions   *ReadVersions
}

func (c *PreparedCall) Run(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c.Tool.Run == nil {
		return "", fmt.Errorf("tool %s has no implementation", c.Tool.Name)
	}
	if c.workspace != nil && c.change == nil {
		return "", errors.New("file change requires staging")
	}
	if c.change != nil {
		out, err := c.workspace.commit(ctx, c.change)
		if err == nil && c.Versions != nil {
			if info, statErr := os.Stat(c.path); statErr == nil {
				c.Versions.files.Store(c.path, info)
			} else {
				c.Versions.files.Delete(c.path)
			}
		}
		return out, err
	}
	if c.Versions != nil && c.path != "" {
		info, err := os.Stat(c.path)
		if err != nil {
			return "", err
		}
		out, err := c.Tool.Run(ctx, c.Args)
		if err == nil {
			c.Versions.files.Store(c.path, info)
		}
		return out, err
	}
	return c.Tool.Run(ctx, c.Args)
}

func (t *Tool) Prepare(raw json.RawMessage) (*PreparedCall, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	args, err := t.validate(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid arguments for %s: %w", t.Name, err)
	}
	call := &PreparedCall{
		Tool: t, Args: bytes.Clone(raw), Target: t.target(args, raw),
		Concurrent: t.ReadOnly, MayWrite: !t.ReadOnly,
	}
	switch CanonicalName(t.Name) {
	case "edit", "write":
		if verify, ok := args["verify"].(bool); ok {
			// The agent consumes this flag. Direct file execution revalidates
			// its arguments against the original native schema.
			call.Verify = verify
			delete(args, "verify")
			call.Args, err = json.Marshal(args)
			if err != nil {
				return nil, err
			}
		}
	case "task":
		// A child can run writes unless explicitly restricted. Its own
		// permissions are enforced on each child tool invocation.
		readOnly, _ := args["readonly"].(bool)
		isolated, _ := args["isolate"].(bool)
		call.Concurrent, call.MayWrite = readOnly, !readOnly && !isolated
	case "run_board":
		call.Concurrent, call.MayWrite = false, true
	case "lsp":
		// Each query starts a language server. Bound concurrent indexing work.
		call.Concurrent = false
	case "create_goal", "get_goal", "set_goal_budget", "update_goal",
		"cron_create", "cron_list", "cron_delete", "todo_write",
		"job_kill", "job_output", "task_board", "send_message", "request_help", "handoff", "broadcast_message", "wait_agent",
		"ask_user", "notify_user", "exit_plan_mode", "tool_search":
		// Serialize session state changes, prompts and output cursors.
		call.Concurrent, call.MayWrite = false, false
	}
	return call, nil
}

// Direct users of the file tools also get validation, even without an agent.
func checkedFileTool(t *Tool) *Tool {
	run := t.Run
	t.Run = func(ctx context.Context, raw json.RawMessage) (string, error) {
		if _, err := t.validate(raw); err != nil {
			return "", fmt.Errorf("invalid arguments for %s: %w", t.Name, err)
		}
		return run(ctx, raw)
	}
	return t
}

func (t *Tool) validate(raw json.RawMessage) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	value, err := decodeArgument(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after arguments")
	}
	args, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("expected an object")
	}
	schema, _ := t.Params.(map[string]any)
	if b, ok := t.Params.(json.RawMessage); ok {
		if err := json.Unmarshal(b, &schema); err != nil {
			return nil, fmt.Errorf("invalid tool schema: %w", err)
		}
	}
	if err := validateValue(args, schema); err != nil {
		return nil, err
	}
	for key := range args {
		if key != t.MainArgKey && strings.EqualFold(key, t.MainArgKey) {
			return nil, fmt.Errorf("use %q instead of %q", t.MainArgKey, key)
		}
	}
	switch CanonicalName(t.Name) {
	case "read", "write", "edit":
		if args["path"] == "" {
			return nil, errors.New("path is required")
		}
		if CanonicalName(t.Name) == "edit" {
			return args, validateEdit(args)
		}
	case "bash":
		if command, ok := args["command"].(string); ok && strings.TrimSpace(command) == "" {
			return nil, errors.New("command is required")
		}
	}
	return args, nil
}

// A map unmarshal silently discards duplicate keys. Reject duplicates before
// they can give the permission check and the Go struct different arguments.
func decodeArgument(dec *json.Decoder, depth int) (any, error) {
	if depth > 256 {
		return nil, errors.New("arguments nested too deeply")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch tok {
	case json.Delim('{'):
		obj := make(map[string]any)
		keys := make(map[string]bool)
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return nil, err
			}
			k := key.(string)
			folded := strings.ToUpper(k)
			if keys[folded] {
				return nil, fmt.Errorf("duplicate key %q", k)
			}
			keys[folded] = true
			obj[k], err = decodeArgument(dec, depth+1)
			if err != nil {
				return nil, err
			}
		}
		_, err = dec.Token()
		return obj, err
	case json.Delim('['):
		var items []any
		for dec.More() {
			v, err := decodeArgument(dec, depth+1)
			if err != nil {
				return nil, err
			}
			items = append(items, v)
		}
		_, err = dec.Token()
		return items, err
	default:
		return tok, nil
	}
}

// Native schemas use []string. MCP schemas arrive as JSON arrays.
func stringList(value any) []string {
	if values, ok := value.([]string); ok {
		return values
	}
	list, _ := value.([]any)
	var out []string
	for _, element := range list {
		s, ok := element.(string)
		if !ok {
			return nil
		}
		out = append(out, s)
	}
	return out
}

// Check the schema vocabulary used by native tools. MCP servers remain
// responsible for their additional JSON Schema constraints.
func validateValue(v any, schema map[string]any) error {
	typ, _ := schema["type"].(string)
	valid := true
	switch typ {
	case "object":
		_, valid = v.(map[string]any)
	case "array":
		_, valid = v.([]any)
	case "string":
		_, valid = v.(string)
	case "boolean":
		_, valid = v.(bool)
	case "number":
		_, valid = v.(json.Number)
	case "integer":
		n, ok := v.(json.Number)
		_, err := n.Int64()
		valid = ok && err == nil
	case "null":
		valid = v == nil
	}
	if !valid {
		return fmt.Errorf("expected %s", typ)
	}
	switch value := v.(type) {
	case string:
		if enum := stringList(schema["enum"]); len(enum) > 0 && !slices.Contains(enum, value) {
			return fmt.Errorf("expected one of %s", strings.Join(enum, ", "))
		}
	case []any:
		item, _ := schema["items"].(map[string]any)
		for i, element := range value {
			if err := validateValue(element, item); err != nil {
				return fmt.Errorf("item %d: %w", i+1, err)
			}
		}
	case map[string]any:
		for _, k := range stringList(schema["required"]) {
			if _, ok := value[k]; !ok {
				return fmt.Errorf("%s is required", k)
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for k, field := range value {
			p, known := props[k]
			if !known {
				if schema["additionalProperties"] == false {
					return fmt.Errorf("unknown field %q", k)
				}
				for name := range props {
					if strings.EqualFold(name, k) {
						return fmt.Errorf("use %q instead of %q", name, k)
					}
				}
			}
			child, _ := p.(map[string]any)
			if err := validateValue(field, child); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
		}
	}
	return nil
}

// WithVerification extends only this agent's native edit schemas. No command
// or policy can be supplied by the model; the app owns the configured checks.
func WithVerification(t *Tool) *Tool {
	if name := CanonicalName(t.Name); name != "write" && name != "edit" {
		return t
	}
	params, ok := t.Params.(map[string]any)
	if !ok {
		return t
	}
	props, ok := params["properties"].(map[string]any)
	if !ok {
		return t
	}
	params, props = maps.Clone(params), maps.Clone(props)
	props["verify"] = Param("boolean", "Run configured checks after this batch of changes and return the result. Set on the last edit or write.")
	params["properties"] = props
	copy := *t
	copy.Params = params
	return &copy
}
