// Package config loads theEngine's settings.
package config

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/mcp"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/protect"
)

const DefaultModel = "gpt-6-luna"

type Profile struct {
	TokenBudget  int      `json:"token_budget,omitempty"`
	Timeout      int      `json:"timeout_seconds,omitempty"`
	Instructions string   `json:"instructions,omitempty"`
	Model        string   `json:"model,omitempty"`
	Readonly     bool     `json:"readonly,omitempty"`
	Tools        []string `json:"tools"`
	MaxSteps     int      `json:"max_steps,omitempty"`
}

// ModelPricing holds USD rates per 1M tokens for custom cost tracking.
type ModelPricing struct {
	Input  float64  `json:"input"`
	Cached *float64 `json:"cached,omitempty"` // defaults to Input when omitted
	Output float64  `json:"output"`
}

// Config is merged from defaults, OPENAI_* env vars, ~/.theengine/config.json,
// trusted ./.theengine/config.json, THEENGINE_* env vars and finally flags.
type Config struct {
	MaxAgents        int  `json:"max_agents,omitempty"`
	MaxAgentDepth    int  `json:"max_agent_depth,omitempty"`
	AgentTokenBudget int  `json:"agent_token_budget,omitempty"`
	AgentTimeout     int  `json:"agent_timeout_seconds,omitempty"`
	PeerMessaging    bool `json:"peer_messaging,omitempty"`
	// Explicit project and command-line overrides take priority over a user default.
	ProviderOverride    bool                    `json:"-"`
	ModelOverride       bool                    `json:"-"`
	Sandbox             protect.Policy          `json:"sandbox"`
	LSP                 bool                    `json:"lsp"`
	BaseURL             string                  `json:"base_url"`
	APIKey              string                  `json:"api_key"` // may reference env vars, e.g. "$GROQ_API_KEY"
	Model               string                  `json:"model"`
	Profiles            map[string]Profile      `json:"profiles,omitempty"`
	SubagentModel       string                  `json:"subagent_model,omitempty"`
	ReasoningEffort     string                  `json:"reasoning_effort"`
	MaxTokens           int                     `json:"max_tokens"`
	ContextWindow       int                     `json:"context_window"`
	ModelContextWindows map[string]int          `json:"model_context_windows,omitempty"`
	StreamIdleSeconds   int                     `json:"stream_idle_timeout_seconds"`
	MaxSteps            int                     `json:"max_steps"`
	MaxRetries          int                     `json:"max_retries"`
	Permission          string                  `json:"permission"`               // allow, ask (default) or readonly
	ShiftTabMode        string                  `json:"shift_tab_mode,omitempty"` // "cycle" (default: ask -> plan -> allow) or "plan"
	Pricing             map[string]ModelPricing `json:"pricing,omitempty"`
	Allow               []string                `json:"allow"`
	Deny                []string                `json:"deny"`
	Verify              []string                `json:"verify,omitempty"` // shell commands run on stop after file edits
	SearchURL           string                  `json:"search_url,omitempty"`
	WorkspaceDirs       []string                `json:"workspace_dirs,omitempty"`
	AllowExternalReads  bool                    `json:"allow_external_reads,omitempty"`
	MCPServers          map[string]mcp.Server   `json:"mcp_servers"`
}

// LoadWithTrust asks about project settings before expanding any project
// environment references. The decision applies only to the bytes reviewed.
func LoadWithTrust(approve func(project Config) bool) (Config, error) {
	cfg := Config{
		BaseURL:           cmp.Or(os.Getenv("OPENAI_BASE_URL"), "https://api.openai.com/v1"),
		APIKey:            os.Getenv("OPENAI_API_KEY"),
		Model:             DefaultModel,
		ContextWindow:     300000,
		StreamIdleSeconds: 120,
		MaxSteps:          200,
		MaxRetries:        4,
		Permission:        permissions.Ask,
	}
	userPath := filepath.Join(HomeDir(), "config.json")
	if err := cfg.readFile(userPath, nil); err != nil {
		return cfg, fmt.Errorf("%s: %w", userPath, err)
	}
	userURL, userKey := cfg.BaseURL, cfg.APIKey
	projectPath := filepath.Join(".theengine", "config.json")
	err := cfg.readFile(projectPath, func(project Config) bool {
		return approve != nil && approve(project)
	})
	if err != nil {
		return cfg, fmt.Errorf("%s: %w", projectPath, err)
	}
	// A standalone engine key belongs to the user-selected endpoint.
	if base := os.Getenv("THEENGINE_BASE_URL"); base != "" {
		if !sameEndpoint(cfg.BaseURL, base) {
			cfg.APIKey = ""
			if sameEndpoint(userURL, base) {
				cfg.APIKey = userKey
			}
		}
		cfg.BaseURL = base
		cfg.APIKey = cmp.Or(os.Getenv("THEENGINE_API_KEY"), cfg.APIKey)
	} else if sameEndpoint(userURL, cfg.BaseURL) {
		cfg.APIKey = cmp.Or(os.Getenv("THEENGINE_API_KEY"), cfg.APIKey)
	}
	cfg.ProviderOverride = cfg.ProviderOverride || os.Getenv("THEENGINE_BASE_URL") != "" || os.Getenv("THEENGINE_API_KEY") != ""
	cfg.ModelOverride = cfg.ModelOverride || os.Getenv("THEENGINE_MODEL") != ""
	cfg.SearchURL = cmp.Or(os.Getenv("THEENGINE_SEARCH_URL"), cfg.SearchURL)
	cfg.Model = cmp.Or(os.Getenv("THEENGINE_MODEL"), cfg.Model)
	cfg.SubagentModel = cmp.Or(os.Getenv("THEENGINE_SUBAGENT_MODEL"), cfg.SubagentModel)
	cfg.ReasoningEffort = cmp.Or(os.Getenv("THEENGINE_REASONING_EFFORT"), cfg.ReasoningEffort)
	return cfg, nil
}

func sameEndpoint(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

func (cfg *Config) readFile(path string, review func(Config) bool) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var project Config
	if review != nil {
		if err := json.Unmarshal(data, &project); err != nil {
			return err
		}
		if !review(project) {
			cfg.Deny = mergeUnique(cfg.Deny, project.Deny)
			return nil
		}
	}
	previousSandbox := cfg.Sandbox
	previousSandbox.PassEnv = slices.Clone(previousSandbox.PassEnv)
	previousURL := cfg.BaseURL
	previousDeny := slices.Clone(cfg.Deny)
	raw := struct {
		*Config
		APIKey *string `json:"api_key"`
	}{Config: cfg}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if review != nil {
		cfg.Sandbox = previousSandbox
		cfg.ProviderOverride = raw.APIKey != nil || project.BaseURL != ""
		cfg.ModelOverride = project.Model != ""
	}
	cfg.Deny = mergeUnique(previousDeny, cfg.Deny)
	if raw.APIKey != nil {
		cfg.APIKey = os.ExpandEnv(*raw.APIKey)
	} else if !sameEndpoint(previousURL, cfg.BaseURL) {
		cfg.APIKey = ""
	}
	return cfg.validate()
}

func (cfg Config) validate() error {
	if cfg.MaxAgents < 0 || cfg.MaxAgents > 64 || cfg.MaxAgentDepth < 0 || cfg.MaxAgentDepth > 8 || cfg.AgentTimeout < 0 || cfg.AgentTimeout > 86400 || cfg.AgentTokenBudget < 0 {
		return errors.New("invalid agent limits (max_agents 0–64, max_agent_depth 0–8, agent_timeout_seconds 0–86400, nonnegative token budget)")
	}
	for name, profile := range cfg.Profiles {
		if strings.TrimSpace(name) == "" || name == "coder" || name == "explore" || name == "plan" || name == "research" || profile.MaxSteps < 0 || profile.TokenBudget < 0 || profile.Timeout < 0 || profile.Timeout > 86400 {
			return fmt.Errorf("invalid or reserved agent profile %q", name)
		}
	}
	switch cfg.Permission {
	case permissions.Ask, permissions.Allow, permissions.ReadOnly:
	default:
		return fmt.Errorf("permission must be %q, %q or %q, got %q", permissions.Ask, permissions.Allow, permissions.ReadOnly, cfg.Permission)
	}
	switch cfg.ShiftTabMode {
	case "", "cycle", "plan":
	default:
		return fmt.Errorf("shift_tab_mode must be \"cycle\" or \"plan\", got %q", cfg.ShiftTabMode)
	}
	if cfg.StreamIdleSeconds < 0 || cfg.StreamIdleSeconds > 86400 {
		return errors.New("stream_idle_timeout_seconds must be between 0 and 86400")
	}
	for name, window := range cfg.ModelContextWindows {
		if strings.TrimSpace(name) == "" || window <= 0 {
			return fmt.Errorf("invalid context window for model %q", name)
		}
	}
	for name, p := range cfg.Pricing {
		if p.Input < 0 || p.Output < 0 || (p.Cached != nil && *p.Cached < 0) {
			return fmt.Errorf("pricing for %q must not be negative", name)
		}
	}
	if cfg.Model == "" {
		return errors.New("model must not be empty")
	}
	if cfg.BaseURL == "" {
		return errors.New("base_url must not be empty")
	}
	if cfg.ContextWindow < 0 || cfg.MaxTokens < 0 || cfg.MaxSteps < 0 || cfg.MaxRetries < 0 {
		return errors.New("numeric limits must not be negative")
	}
	return nil
}

// HomeDir is theEngine's state directory: $THEENGINE_HOME or ~/.theengine.
func HomeDir() string {
	if d := os.Getenv("THEENGINE_HOME"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".theengine")
}

func mergeUnique(a, b []string) []string {
	if len(a) == 0 {
		return b
	}
	out := slices.Clone(a)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
