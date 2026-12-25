package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	home := t.TempDir()
	t.Setenv("THEENGINE_HOME", home)
	t.Setenv("THEENGINE_MODEL", "")
	t.Chdir(t.TempDir())
	cfg, err := LoadWithTrust(nil)
	if err != nil || cfg.Model != DefaultModel || cfg.ContextWindow != 300000 || cfg.Permission != "ask" {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"model":"m1","permission":"ask"}`), 0o644)
	if cfg, err = LoadWithTrust(nil); err != nil || cfg.Model != "m1" || cfg.Permission != "ask" {
		t.Fatalf("file: %+v %v", cfg, err)
	}
	t.Setenv("THEENGINE_MODEL", "m2")
	if cfg, _ = LoadWithTrust(nil); cfg.Model != "m2" {
		t.Errorf("env override: %q", cfg.Model)
	}
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"subagent_model":"sub-1"}`), 0o644)
	t.Setenv("THEENGINE_SUBAGENT_MODEL", "")
	if cfg, err = LoadWithTrust(nil); err != nil || cfg.SubagentModel != "sub-1" {
		t.Errorf("subagent_model file: %q %v", cfg.SubagentModel, err)
	}
	t.Setenv("THEENGINE_SUBAGENT_MODEL", "sub-env")
	if cfg, err = LoadWithTrust(nil); err != nil || cfg.SubagentModel != "sub-env" {
		t.Errorf("subagent_model env: %q %v", cfg.SubagentModel, err)
	}
	// Literal $ in env API key should not be expanded, while $VAR in config.json should.
	t.Setenv("CUSTOM_SECRET", "from-json-var")
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"api_key":"$CUSTOM_SECRET"}`), 0o644)
	t.Setenv("THEENGINE_API_KEY", "")
	if cfg, err = LoadWithTrust(nil); err != nil || cfg.APIKey != "from-json-var" {
		t.Errorf("json api_key expansion: %q %v", cfg.APIKey, err)
	}
	t.Setenv("THEENGINE_API_KEY", "sk-lit$NOTEXPANDED-123")
	if cfg, err = LoadWithTrust(nil); err != nil || cfg.APIKey != "sk-lit$NOTEXPANDED-123" {
		t.Errorf("env api_key should be verbatim: %q %v", cfg.APIKey, err)
	}
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"permission":"alow"}`), 0o644)
	if _, err = LoadWithTrust(nil); err == nil || !strings.Contains(err.Error(), "alow") {
		t.Errorf("invalid permission accepted: %v", err)
	}
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"base_url":""}`), 0o644)
	if _, err = LoadWithTrust(nil); err == nil {
		t.Errorf("empty base_url accepted")
	}
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"max_retries":-1}`), 0o644)
	if _, err = LoadWithTrust(nil); err == nil {
		t.Errorf("negative max_retries accepted")
	}

	// Project config may add deny rules, but cannot wipe global deny rules.
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"deny":["bash:rm -rf*"]}`), 0o644)
	os.MkdirAll(".theengine", 0o755)
	os.WriteFile(filepath.Join(".theengine", "config.json"), []byte(`{"deny":["bash:deploy*"]}`), 0o644)
	cfg, err = LoadWithTrust(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Deny, ","); got != "bash:rm -rf*,bash:deploy*" {
		t.Errorf("merged deny rules = %q", got)
	}
	os.WriteFile(filepath.Join(".theengine", "config.json"), []byte(`{"deny":[]}`), 0o644)
	cfg, err = LoadWithTrust(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Deny, ","); got != "bash:rm -rf*" {
		t.Errorf("project config cleared global deny rules: %q", got)
	}
}

func TestModelBudgets(t *testing.T) {
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	cfg, err := LoadWithTrust(nil)
	if err != nil || cfg.StreamIdleSeconds != 120 {
		t.Fatalf("default timeout: %d, %v", cfg.StreamIdleSeconds, err)
	}
	for _, data := range []string{`{"stream_idle_timeout_seconds":-1}`, `{"model_context_windows":{"small":0}}`} {
		if err := os.WriteFile(filepath.Join(HomeDir(), "config.json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWithTrust(nil); err == nil {
			t.Errorf("accepted invalid settings: %s", data)
		}
	}
}

func TestAgentLimits(t *testing.T) {
	home := t.TempDir()
	t.Setenv("THEENGINE_HOME", home)
	t.Chdir(t.TempDir())
	for _, data := range []string{`{"max_agents":65}`, `{"max_agent_depth":9}`, `{"agent_timeout_seconds":-1}`, `{"agent_token_budget":-1}`, `{"profiles":{"lead":{"token_budget":-1}}}`} {
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWithTrust(nil); err == nil {
			t.Error("accepted invalid config", data)
		}
	}
}
