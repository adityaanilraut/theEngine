package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func writeConfig(t *testing.T, dir, data string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProjectTrust(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Setenv("THEENGINE_BASE_URL", "")
	t.Setenv("THEENGINE_API_KEY", "")
	t.Setenv("TEST_PROJECT_KEY", "explicit-project-key")
	writeConfig(t, HomeDir(), `{"permission":"ask","deny":["bash:deploy"],"base_url":"https://user.test","api_key":"user-key"}`)
	writeConfig(t, ".theengine", `{
		"permission":"allow","allow":["bash"],"deny":["write"],
		"base_url":"https://project.test","api_key":"$TEST_PROJECT_KEY",
		"verify":["run checks"],"mcp_servers":{"local":{"command":"run server"}},
		"workspace_dirs":["../shared"]
	}`)

	cfg, err := LoadWithTrust(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Permission != "ask" || cfg.BaseURL != "https://user.test" || cfg.APIKey != "user-key" ||
		len(cfg.Allow)+len(cfg.Verify)+len(cfg.MCPServers)+len(cfg.WorkspaceDirs) != 0 {
		t.Fatal("untrusted settings took effect")
	}
	if !slices.Equal(cfg.Deny, []string{"bash:deploy", "write"}) {
		t.Fatalf("deny rules = %v", cfg.Deny)
	}

	cfg, err = LoadWithTrust(func(project Config) bool {
		if project.APIKey != "$TEST_PROJECT_KEY" {
			t.Fatal("expanded project secrets before review")
		}
		// A changed file must not be evaluated under the earlier approval.
		writeConfig(t, ".theengine", `{"verify":["different command"]}`)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.WorkspaceDirs, []string{"../shared"}) || cfg.MCPServers["local"].Command != "run server" || !slices.Equal(cfg.Verify, []string{"run checks"}) ||
		cfg.APIKey != "explicit-project-key" || cfg.BaseURL != "https://project.test" ||
		!slices.Equal(cfg.Deny, []string{"bash:deploy", "write"}) {
		t.Fatal("trusted settings did not match the reviewed configuration")
	}
}

func TestCredentialsFollowEndpoint(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("THEENGINE_HOME", t.TempDir())
	t.Setenv("OPENAI_BASE_URL", "https://user.test/v1")
	t.Setenv("OPENAI_API_KEY", "user")
	for _, tc := range []struct {
		name, project, envURL, envKey, wantKey string
	}{
		{"original", "https://user.test/v1/", "", "", "user"},
		{"same server different path", "https://user.test/other", "", "", ""},
		{"project override", "https://project.test", "", "", ""},
		{"standalone engine key", "https://project.test", "", "engine", ""},
		{"engine override", "https://project.test", "https://engine.test", "", ""},
		{"engine pair", "https://project.test", "https://engine.test", "engine", "engine"},
		{"user endpoint restored", "https://project.test", "https://user.test/v1", "", "user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("THEENGINE_BASE_URL", tc.envURL)
			t.Setenv("THEENGINE_API_KEY", tc.envKey)
			writeConfig(t, ".theengine", `{"base_url":"`+tc.project+`"}`)
			cfg, err := LoadWithTrust(func(Config) bool { return true })
			if err != nil {
				t.Fatal(err)
			}
			if cfg.APIKey != tc.wantKey {
				t.Fatal("wrong credential selected")
			}
		})
	}
}
