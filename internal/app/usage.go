package app

import (
	"maps"
	"sync"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/session"
)

// Older sessions stored only aggregate counts. Attribute them once on load.
func savedUsage(s *session.Session) agent.UsageStats {
	st := agent.UsageStats(s.Usage)
	if !st.HasCost && st.Unpriced == nil && st.PromptTokens+st.CompletionTokens > 0 {
		st.Unpriced = map[string]llm.TokenCounts{s.Model: {Input: st.PromptTokens, Cached: st.CachedTokens, Output: st.CompletionTokens}}
	}
	return st
}

// Each child persists its own cumulative usage. Replace its snapshot on
// checkpoint so a resume or repeated save can never double-count the bill.
type childUsage struct {
	mu   sync.Mutex
	byID map[string]agent.UsageStats
}

func (c *childUsage) load(parent *session.Session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byID = make(map[string]agent.UsageStats)
	if parent.Revision == 0 {
		return
	}
	for _, child := range parent.Descendants() {
		c.byID[child.ID] = savedUsage(child)
	}
}

func (c *childUsage) set(id string, st agent.UsageStats) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byID == nil {
		c.byID = make(map[string]agent.UsageStats)
	}
	c.byID[id] = st
}

func (c *childUsage) total(st agent.UsageStats) agent.UsageStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.byID) == 0 {
		return st
	}
	st.Unpriced = maps.Clone(st.Unpriced)
	for _, child := range c.byID {
		st.Steps += child.Steps
		st.PromptTokens += child.PromptTokens
		st.CompletionTokens += child.CompletionTokens
		st.CachedTokens += child.CachedTokens
		st.ReasoningTokens += child.ReasoningTokens
		st.HasCost = st.HasCost || child.HasCost
		st.Cost += child.Cost
		for model, tokens := range child.Unpriced {
			if st.Unpriced == nil {
				st.Unpriced = make(map[string]llm.TokenCounts)
			}
			counts := st.Unpriced[model]
			counts.Input += tokens.Input
			counts.Cached += tokens.Cached
			counts.Output += tokens.Output
			st.Unpriced[model] = counts
		}
	}
	return st
}
