package app

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

// modelPrice holds USD per 1M tokens.
type modelPrice struct {
	input  float64
	cached float64
	output float64
}

// knownPrices maps lowercase model prefixes (longest match wins) to approximate
// API list pricing in USD per 1M tokens. Provider-reported usage.cost always
// takes precedence over this table.
var knownPrices = []struct {
	match string
	price modelPrice
}{
	{"gpt-4.1-nano", modelPrice{0.10, 0.025, 0.40}},
	{"gpt-4.1-mini", modelPrice{0.40, 0.10, 1.60}},
	{"gpt-4.1", modelPrice{2.00, 0.50, 8.00}},
	{"gpt-4o-mini", modelPrice{0.15, 0.075, 0.60}},
	{"gpt-4o", modelPrice{2.50, 1.25, 10.00}},
	{"o4-mini", modelPrice{1.10, 0.275, 4.40}},
	{"o3-mini", modelPrice{1.10, 0.55, 4.40}},
	{"o3", modelPrice{2.00, 0.50, 8.00}},
	{"claude-opus-4", modelPrice{15.00, 1.50, 75.00}},
	{"claude-sonnet-4", modelPrice{3.00, 0.30, 15.00}},
	{"claude-3.5-sonnet", modelPrice{3.00, 0.30, 15.00}},
	{"claude-3-5-sonnet", modelPrice{3.00, 0.30, 15.00}},
	{"claude-3.5-haiku", modelPrice{0.80, 0.08, 4.00}},
	{"claude-3-5-haiku", modelPrice{0.80, 0.08, 4.00}},
	{"claude-3-opus", modelPrice{15.00, 1.50, 75.00}},
	{"gemini-2.5-pro", modelPrice{1.25, 0.31, 10.00}},
	{"gemini-2.5-flash", modelPrice{0.30, 0.075, 2.50}},
	{"deepseek-reasoner", modelPrice{0.55, 0.14, 2.19}},
	{"deepseek-chat", modelPrice{0.27, 0.07, 1.10}},
}

func lookupModelPrice(model string, custom map[string]config.ModelPricing) (modelPrice, bool) {
	raw := strings.ToLower(strings.TrimSpace(model))
	name := raw
	// Strip provider prefix such as "openai/" or "anthropic/".
	if _, after, ok := strings.Cut(name, "/"); ok {
		name = after
	}
	// Prefer exact names, then the longest prefix. Break normalized
	// ties by the original key so map iteration cannot affect the bill.
	var best string
	var exact bool
	bestLen := 0
	for k := range custom {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" || (!strings.HasPrefix(raw, key) && !strings.HasPrefix(name, key)) {
			continue
		}
		match := key == raw || key == name
		if exact && !match {
			continue
		}
		if match == exact && (len(key) < bestLen || (len(key) == bestLen && k > best)) {
			continue
		}
		best, bestLen, exact = k, len(key), match
	}
	if best != "" {
		p := custom[best]
		cached := p.Input
		if p.Cached != nil {
			cached = *p.Cached
		}
		return modelPrice{p.Input, cached, p.Output}, true
	}
	for _, entry := range knownPrices {
		if strings.HasPrefix(name, entry.match) {
			return entry.price, true
		}
	}
	return modelPrice{}, false
}

// estimateCost returns total USD cost, cache savings, source ("reported" or
// "estimated"), and whether a cost figure is available.
func estimateCost(model string, st agent.UsageStats, custom map[string]config.ModelPricing) (cost, savings float64, source string, ok bool) {
	counts := st.Unpriced
	if len(counts) == 0 {
		if st.HasCost {
			return st.Cost, 0, "reported", true
		}
		if st.PromptTokens+st.CompletionTokens == 0 {
			return 0, 0, "", false
		}
		counts = map[string]llm.TokenCounts{model: {Input: st.PromptTokens, Cached: st.CachedTokens, Output: st.CompletionTokens}}
	}
	cost = st.Cost
	for name, usage := range counts {
		p, found := lookupModelPrice(name, custom)
		if !found {
			return 0, 0, "", false
		}
		cached := min(usage.Input, usage.Cached)
		cost += (float64(usage.Input-cached)*p.input + float64(cached)*p.cached + float64(usage.Output)*p.output) / 1_000_000
		savings += float64(cached) * max(0, p.input-p.cached) / 1_000_000
	}
	return cost, savings, "estimated", true
}

func formatCommas(n int) string {
	s := strconv.Itoa(n)
	start := 0
	if n < 0 {
		start = 1
	}
	for i := len(s) - 3; i > start; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func formatContextBar(tokens, contextSize, width int) string {
	full, empty := textutil.ContextBar(tokens, contextSize, width)
	return full + empty
}

func (app *App) usage(running bool) (agent.UsageStats, int, int) {
	a := app.agent
	if running {
		return a.Snapshot()
	}
	return a.Stats(), a.Tokens(), len(a.Messages)
}

func (app *App) formatTokensReport(running bool) string {
	a := app.agent
	main, tokens, msgs := app.usage(running)
	st := app.children.total(main)
	ctxWin := a.ContextWindow
	budget := a.InputBudget()

	var b strings.Builder
	b.WriteString("Tokens & Context\n")
	fmt.Fprintf(&b, "  Model          %s\n", a.Model)
	if ctxWin > 0 {
		pct := min(100, (tokens*100)/ctxWin)
		bar := formatContextBar(tokens, ctxWin, 20)
		fmt.Fprintf(&b, "  Context        [%s] %s / %s (%d%%)\n", bar, formatCommas(tokens), formatCommas(ctxWin), pct)
		rem := max(0, ctxWin-tokens)
		budgetPct := min(100, (budget*100)/ctxWin)
		fmt.Fprintf(&b, "  Remaining      %s tokens · auto-compact at %s (%d%%)\n", formatCommas(rem), formatCommas(budget), budgetPct)
	} else {
		fmt.Fprintf(&b, "  Context        ~%s tokens (context window not set)\n", formatCommas(tokens))
	}
	if msgs > 0 {
		fmt.Fprintf(&b, "  Messages       %d in context\n", msgs)
	}
	b.WriteString("\n")
	if st.Steps == 0 && st.PromptTokens == 0 && st.CompletionTokens == 0 {
		b.WriteString("Session Usage\n  No API usage recorded yet in this session.")
		return b.String()
	}
	fmt.Fprintf(&b, "Session Usage (%d steps)\n", st.Steps)
	if st.Steps > main.Steps {
		fmt.Fprintf(&b, "  Main agent     %s tokens\n", formatCommas(main.PromptTokens+main.CompletionTokens))
		fmt.Fprintf(&b, "  Subagents      %s tokens\n", formatCommas(st.PromptTokens+st.CompletionTokens-main.PromptTokens-main.CompletionTokens))
	}
	fmt.Fprintf(&b, "  Input          %s tokens\n", formatCommas(st.PromptTokens))
	if st.PromptTokens > 0 {
		cached := min(st.CachedTokens, st.PromptTokens)
		uncached := max(0, st.PromptTokens-cached)
		fmt.Fprintf(&b, "    Uncached     %s\n", formatCommas(uncached))
		fmt.Fprintf(&b, "    Cached       %s (%d%% hit rate)\n", formatCommas(cached), cached*100/st.PromptTokens)
	}
	fmt.Fprintf(&b, "  Output         %s tokens\n", formatCommas(st.CompletionTokens))
	fmt.Fprintf(&b, "  Total          %s tokens\n", formatCommas(st.PromptTokens+st.CompletionTokens))
	if cost, savings, source, ok := estimateCost(a.Model, st, app.cfg.Pricing); ok {
		label := "Est. cost"
		if source == "reported" {
			label = "Cost"
		}
		line := fmt.Sprintf("  %-14s %s", label, textutil.FormatUSD(cost))
		if savings > 0 {
			line += fmt.Sprintf(" (saved %s via cache)", textutil.FormatUSD(savings))
		}
		b.WriteString(line)
	} else {
		b.WriteString("  Cost           n/a (pricing unavailable for one or more models)")
	}
	return b.String()
}

func (app *App) formatStatusSummary(running bool) string {
	a := app.agent
	main, tokens, _ := app.usage(running)
	st := app.children.total(main)
	app.mu.Lock()
	planning := app.sess.PlanMode
	app.mu.Unlock()
	status := fmt.Sprintf("model %s · session %s · ~%d/%d tokens · permission %s",
		app.modelLabel(), app.sess.ID, tokens, a.ContextWindow, cmp.Or(app.permissionLabel(), app.perm.Mode))
	if planning {
		status += " · plan mode"
	}
	if g := app.goal.Snapshot(); g.Objective != "" {
		status += fmt.Sprintf(" · goal %s (%d steps, %d tokens)", g.Status, g.Steps, g.Tokens)
	}
	status += " · thinking " + cmp.Or(a.ReasoningEffort, "default")
	if st.PromptTokens > 0 {
		status += fmt.Sprintf(" · cache %d%% (%d/%d)", st.CachedTokens*100/st.PromptTokens, st.CachedTokens, st.PromptTokens)
	}
	if cost, _, _, ok := estimateCost(a.Model, st, app.cfg.Pricing); ok {
		status += " · " + textutil.FormatUSD(cost)
	}
	return status
}
