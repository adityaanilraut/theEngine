package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/tools"
)

var invalidToolChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

const maxToolPages = 100

func (c *Client) listTools(ctx context.Context) ([]*tools.Tool, error) {
	var ts []*tools.Tool
	seenNames := map[string]bool{}
	seenCursors := map[string]bool{}
	cursor := ""
	for range maxToolPages {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var res struct {
			Tools []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"inputSchema"`
				Annotations struct {
					ReadOnlyHint bool `json:"readOnlyHint"`
				} `json:"annotations"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, err
		}
		for _, t := range res.Tools {
			var schema any = t.InputSchema
			if trimmed := bytes.TrimSpace(t.InputSchema); len(trimmed) == 0 || string(trimmed) == "null" {
				// Missing input schemas have no declared fields to restrict.
				schema = map[string]any{"type": "object"}
			}
			base := invalidToolChars.ReplaceAllString("mcp__"+c.name+"__"+t.Name, "_")
			name := UniqueToolName(base, seenNames)
			ts = append(ts, &tools.Tool{
				Name:        name,
				Description: t.Description,
				Params:      schema,
				ReadOnly:    t.Annotations.ReadOnlyHint,
				Run:         c.toolRunner(t.Name),
			})
		}
		cursor = res.NextCursor
		if cursor == "" {
			return ts, nil
		}
		if seenCursors[cursor] {
			return nil, fmt.Errorf("mcp %s: tools/list repeated pagination cursor %q", c.name, cursor)
		}
		seenCursors[cursor] = true
	}
	return nil, fmt.Errorf("mcp %s: tools/list exceeded %d pages", c.name, maxToolPages)
}

// UniqueToolName truncates base to 64 characters and appends a numeric suffix
// if needed so the returned name is unique within seen.
func UniqueToolName(base string, seen map[string]bool) string {
	const maxLen = 64
	name := base[:min(len(base), maxLen)]
	if !seen[name] {
		seen[name] = true
		return name
	}
	for n := 2; ; n++ {
		suffix := "_" + strconv.Itoa(n)
		cand := base[:min(len(base), maxLen-len(suffix))] + suffix
		if !seen[cand] {
			seen[cand] = true
			return cand
		}
	}
}

func (c *Client) toolRunner(name string) func(context.Context, json.RawMessage) (string, error) {
	return func(ctx context.Context, args json.RawMessage) (string, error) {
		raw, err := c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
		if err != nil {
			return "", err
		}
		var res struct {
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Data     string `json:"data"`
				MimeType string `json:"mimeType"`
				Resource struct {
					URI      string `json:"uri"`
					Text     string `json:"text"`
					Blob     string `json:"blob"`
					MimeType string `json:"mimeType"`
				} `json:"resource"`
			} `json:"content"`
			StructuredContent json.RawMessage `json:"structuredContent"`
			IsError           bool            `json:"isError"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return "", err
		}
		var parts []string
		for _, ct := range res.Content {
			switch ct.Type {
			case "text":
				parts = append(parts, ct.Text)
			case "image":
				if ct.Data != "" && tools.IsSupportedImageMIME(ct.MimeType) {
					tools.AttachImage(ctx, tools.ImageAttachment{
						Label:    name,
						MIMEType: ct.MimeType,
						Data:     ct.Data,
					})
					parts = append(parts, fmt.Sprintf("[image: %s]", ct.MimeType))
				} else {
					parts = append(parts, fmt.Sprintf("[image content: %s]", ct.MimeType))
				}
			case "resource":
				if ct.Resource.Text != "" || ct.Resource.Blob == "" {
					parts = append(parts, fmt.Sprintf("[resource %s]\n%s", ct.Resource.URI, ct.Resource.Text))
				} else if tools.IsSupportedImageMIME(ct.Resource.MimeType) {
					tools.AttachImage(ctx, tools.ImageAttachment{
						Label:    ct.Resource.URI,
						MIMEType: ct.Resource.MimeType,
						Data:     ct.Resource.Blob,
					})
					parts = append(parts, fmt.Sprintf("[resource image %s: %s]", ct.Resource.URI, ct.Resource.MimeType))
				} else {
					parts = append(parts, fmt.Sprintf("[resource %s: binary %s, %d base64 bytes]", ct.Resource.URI, ct.Resource.MimeType, len(ct.Resource.Blob)))
				}
			default:
				parts = append(parts, fmt.Sprintf("[%s content: %s]", ct.Type, ct.MimeType))
			}
		}
		if sc := bytes.TrimSpace(res.StructuredContent); len(parts) == 0 && len(sc) > 0 && string(sc) != "null" {
			parts = append(parts, string(sc))
		}
		out := strings.Join(parts, "\n")
		if res.IsError {
			return out, errors.New("MCP tool reported an error")
		}
		return out, nil
	}
}
