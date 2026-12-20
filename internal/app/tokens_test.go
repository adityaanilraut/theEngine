package app

import (
	"context"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/llm/llmtest"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

func TestEstimateCostAndFormatting(t *testing.T) {
	// Provider-reported cost takes precedence.
	cost, savings, source, ok := estimateCost("unknown/local", agent.UsageStats{
		Steps: 1, PromptTokens: 1000, CompletionTokens: 200, Cost: 0.0042, HasCost: true,
	}, nil)
	if !ok || source != "reported" || cost != 0.0042 || savings != 0 {
		t.Fatalf("reported cost mismatch: ok=%v source=%q cost=%v savings=%v", ok, source, cost, savings)
	}

	// Built-in pricing handles provider prefixes and calculates cache savings.
	cost, savings, source, ok = estimateCost("anthropic/claude-sonnet-4.5", agent.UsageStats{
		Steps: 2, PromptTokens: 1_000_000, CachedTokens: 800_000, CompletionTokens: 100_000,
	}, nil)
	if !ok || source != "estimated" {
		t.Fatalf("expected estimated pricing, got ok=%v source=%q", ok, source)
	}
	// Uncached 200k @ $3 + cached 800k @ $0.30 + output 100k @ $15 = 0.60 + 0.24 + 1.50 = $2.34
	if textutil.FormatUSD(cost) != "$2.34" {
		t.Fatalf("cost = %s, want $2.34", textutil.FormatUSD(cost))
	}
	// Savings: 800k * ($3 - $0.30) = $2.16
	if textutil.FormatUSD(savings) != "$2.16" {
		t.Fatalf("savings = %s, want $2.16", textutil.FormatUSD(savings))
	}

	// Custom pricing in config overrides built-in table (including explicit cached=0).
	zero := 0.0
	custom := map[string]config.ModelPricing{
		"gpt-6-luna": {Input: 4.0, Cached: &zero, Output: 12.0},
	}
	cost, savings, source, ok = estimateCost("gpt-6-luna", agent.UsageStats{
		Steps: 1, PromptTokens: 1_000_000, CachedTokens: 500_000, CompletionTokens: 100_000,
	}, custom)
	if !ok || source != "estimated" || textutil.FormatUSD(cost) != "$3.20" || textutil.FormatUSD(savings) != "$2.00" {
		t.Fatalf("custom pricing mismatch: ok=%v source=%q cost=%v savings=%v", ok, source, cost, savings)
	}

	// Unknown model without provider cost returns ok=false.
	if _, _, _, ok := estimateCost("my-local-ollama-model", agent.UsageStats{PromptTokens: 500}, nil); ok {
		t.Fatal("expected unknown model to return ok=false")
	}

	if got := formatCommas(128000); got != "128,000" {
		t.Fatalf("formatCommas = %q", got)
	}
	if got := formatContextBar(64000, 128000, 10); got != "█████░░░░░" {
		t.Fatalf("formatContextBar = %q", got)
	}
}

func TestTokensCommandAndTogglePlan(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	client := llmtest.Server(t, func(n int, req llm.ChatRequest) string {
		return llmtest.SSE(
			llmtest.TextDelta("hi"),
			map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
				"usage": map[string]any{
					"prompt_tokens":         10000,
					"completion_tokens":     2000,
					"prompt_tokens_details": map[string]any{"cached_tokens": 7500},
				},
			},
		)
	})
	var logs []string
	fe := &coreTestFrontend{onLog: func(line string) { logs = append(logs, line) }}
	a := New(config.Config{
		BaseURL:       client.BaseURL,
		Model:         "gpt-4o",
		ContextWindow: 128000,
		Permission:    permissions.Ask,
	}, fe, true, "test")
	defer a.Close()
	if err := a.Load(session.New(t.TempDir(), "gpt-4o")); err != nil {
		t.Fatal(err)
	}

	// /tokens and /token alias both work before any API call.
	a.command("/tokens")
	if len(logs) == 0 || !strings.Contains(logs[len(logs)-1], "Tokens & Context") || !strings.Contains(logs[len(logs)-1], "128,000") {
		t.Fatalf("unexpected /tokens output: %q", logs)
	}
	logs = nil
	a.command("/token")
	if len(logs) == 0 || !strings.Contains(logs[len(logs)-1], "No API usage recorded yet") {
		t.Fatalf("unexpected /token output: %q", logs)
	}

	// TogglePlan switches on and off when idle.
	logs = nil
	a.TogglePlan()
	if !a.sess.PlanMode || !strings.Contains(logs[len(logs)-1], "Plan mode enabled") {
		t.Fatalf("TogglePlan on failed: plan=%v logs=%q", a.sess.PlanMode, logs)
	}
	a.TogglePlan()
	if a.sess.PlanMode || !strings.Contains(logs[len(logs)-1], "Plan mode disabled") {
		t.Fatalf("TogglePlan off failed: plan=%v logs=%q", a.sess.PlanMode, logs)
	}

	// TogglePlan refuses while a turn is running.
	_, done, err := a.begin()
	if err != nil {
		t.Fatal(err)
	}
	logs = nil
	a.TogglePlan()
	done()
	if a.sess.PlanMode || !strings.Contains(logs[len(logs)-1], "Cannot toggle plan mode while a turn is running") {
		t.Fatalf("expected busy TogglePlan refusal, plan=%v logs=%q", a.sess.PlanMode, logs)
	}

	// queueInput intercepts /tokens and /status instead of steering the agent.
	logs = nil
	a.queueInput(context.Background(), a.agent, "/tokens")
	if len(logs) == 0 || !strings.Contains(logs[len(logs)-1], "Tokens & Context") {
		t.Fatalf("expected queueInput to handle /tokens, got %q", logs)
	}
	logs = nil
	a.queueInput(context.Background(), a.agent, "/status")
	if len(logs) == 0 || !strings.Contains(logs[len(logs)-1], "model gpt-4o") {
		t.Fatalf("expected queueInput to handle /status, got %q", logs)
	}

	// After a real turn with usage, /tokens reports input, uncached, cached hit rate, output, total, and estimated cost.
	if err := a.Turn("hello"); err != nil {
		t.Fatal(err)
	}
	logs = nil
	a.command("/tokens")
	if len(logs) == 0 {
		t.Fatal("expected /tokens output after turn")
	}
	report := logs[len(logs)-1]
	for _, want := range []string{"10,000 tokens", "2,500", "7,500 (75% hit rate)", "2,000 tokens", "12,000 tokens", "Est. cost", "saved"} {
		if !strings.Contains(report, want) {
			t.Fatalf("/tokens report missing %q:\n%s", want, report)
		}
	}
}

func TestPricingPrecedence(t *testing.T) {
	custom := map[string]config.ModelPricing{
		"gpt":           {Input: 1},
		"gpt-4o":        {Input: 2},
		"openai/gpt-4o": {Input: 3},
	}
	for model, want := range map[string]float64{
		"openai/gpt-4o": 3, "openai/gpt-4o-mini": 3, "other/gpt-4o-mini": 2,
	} {
		price, ok := lookupModelPrice(model, custom)
		if !ok || price.input != want || price.cached != want {
			t.Errorf("%s got %+v, want input and cached rate %v", model, price, want)
		}
	}
}

func TestMixedUsageCost(t *testing.T) {
	stats := agent.UsageStats{Cost: 1, HasCost: true, Unpriced: map[string]llm.TokenCounts{
		"gpt-4o": {Input: 1_000_000}, "gpt-4.1": {Output: 1_000_000},
	}}
	cost, _, source, ok := estimateCost("unrelated", stats, nil)
	if !ok || cost != 11.5 || source != "estimated" {
		t.Fatalf("total=%v source=%s", cost, source)
	}
	stats.Unpriced["unknown"] = llm.TokenCounts{Input: 1}
	if _, _, _, ok := estimateCost("gpt-4o", stats, nil); ok {
		t.Fatal("partial total presented as complete")
	}
}
