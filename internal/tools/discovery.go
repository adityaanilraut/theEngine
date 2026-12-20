package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/textutil"
)

// WithDiscovery keeps native tools and small MCP catalogs available in the
// first request. Only schema delivery changes. Dispatch and permissions still
// use the full, already-filtered set of tools.
func WithDiscovery(available []*Tool) []*Tool {
	const (
		catalogThreshold = 10
		schemaThreshold  = 40 << 10
	)
	var catalog []*Tool
	size := 0
	for _, t := range available {
		if !strings.HasPrefix(t.Name, "mcp__") {
			continue
		}
		catalog = append(catalog, t)
		if len(catalog) < catalogThreshold && size < schemaThreshold {
			schema, _ := json.Marshal(t.Params)
			size += len(t.Description) + len(schema)
		}
	}
	if len(catalog) < catalogThreshold && size < schemaThreshold {
		return available
	}

	// The source registry is shared with other agents. Each agent gets
	// independent selection state and keeps the same definition order.
	active := make([]*Tool, 0, len(available)+1)
	for _, t := range available {
		if !strings.HasPrefix(t.Name, "mcp__") {
			active = append(active, t)
		}
	}
	for i, t := range catalog {
		local := *t
		local.deferred = true
		catalog[i] = &local
	}
	active = append(active, searchTool(catalog))
	return append(active, catalog...)
}

func searchTool(catalog []*Tool) *Tool {
	servers := make([]string, 0)
	for _, t := range catalog {
		server, _, _ := strings.Cut(strings.TrimPrefix(t.Name, "mcp__"), "__")
		servers = append(servers, server)
	}
	slices.Sort(servers)
	return &Tool{
		Name:        "tool_search",
		MainArgKey:  "query",
		ReadOnly:    true,
		Description: "Find MCP tools by name or description. Matching schemas become available on the next step. Servers: " + textutil.OneLine(strings.Join(slices.Compact(servers), ", "), 500),
		Params: Object([]string{"query"}, map[string]any{
			"query":  Param("string", "Keywords such as 'list issues', an exact tool name, or * to browse"),
			"offset": Param("integer", "Skip matches already seen, default 0"),
		}),
		Run: Typed(func(ctx context.Context, in struct {
			Query  string
			Offset int
		}) (string, error) {
			query := strings.ToLower(strings.TrimSpace(in.Query))
			if query == "" || in.Offset < 0 {
				return "", errors.New("provide a query and a nonnegative offset")
			}
			words := strings.Fields(query)
			var matches []*Tool
			for _, t := range catalog {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				if strings.EqualFold(t.Name, query) {
					matches = []*Tool{t}
					break
				}
				haystack := strings.ToLower(t.Name + " " + t.Description)
				if query == "*" || containsAll(haystack, words) {
					matches = append(matches, t)
				}
			}
			if in.Offset >= len(matches) {
				return "No matches on this page. Try fewer keywords or use * to browse.", nil
			}
			const pageSize = 5
			end := in.Offset + min(pageSize, len(matches)-in.Offset)
			var b strings.Builder
			for _, t := range matches[in.Offset:end] {
				t.deferred = false
				fmt.Fprintf(&b, "%s — %s\n", t.Name, textutil.OneLine(t.Description, 180))
			}
			if end < len(matches) {
				fmt.Fprintf(&b, "More matches available with offset %d.", end)
			}
			return b.String(), nil
		}),
	}
}

func containsAll(text string, words []string) bool {
	for _, word := range words {
		if !strings.Contains(text, word) {
			return false
		}
	}
	return true
}
