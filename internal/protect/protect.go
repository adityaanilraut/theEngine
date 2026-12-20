// Package protect centralizes subprocess and output policy.
package protect

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

type Policy struct {
	Enabled bool     `json:"enabled"`
	Network bool     `json:"network"`
	PassEnv []string `json:"pass_env"`
	Root    string   `json:"-"`
}
type key struct{}

func (p Policy) Context(ctx context.Context) context.Context { return context.WithValue(ctx, key{}, p) }
func From(ctx context.Context) Policy                        { p, _ := ctx.Value(key{}).(Policy); return p }

var sensitive = regexp.MustCompile(`(?i)(^|/)(\.env(\.[^/]*)?|\.ssh|\.aws|\.gnupg|\.netrc|\.npmrc|id_rsa|id_ed25519|credentials\.json|[^/]+\.(pem|p12|key))(/|$)`)

func Sensitive(path string) bool { return sensitive.MatchString(filepath.ToSlash(path)) }

var credentials = regexp.MustCompile(`(?i)(bearer\s+|(?:api[_-]?key|password|secret|token)["']?\s*[:=]\s*["']?)[^\s"',}]+|\b(sk-[a-z0-9_-]{16,}|gh[pousr]_[a-z0-9_]{20,}|AKIA[A-Z0-9]{16})\b`)

func Redact(s string) string { return credentials.ReplaceAllString(s, "${1}[REDACTED]") }

func (p Policy) Environment() []string {
	var env []string
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(k) {
		case "PATH", "LANG", "LC_ALL", "TERM", "HOME", "USER", "TMPDIR", "TMP", "TEMP", "SYSTEMROOT", "COMSPEC", "USERPROFILE", "PATHEXT":
		default:
			if !slices.Contains(p.PassEnv, k) {
				continue
			}
		}
		env = append(env, entry)
	}
	return env
}

// Wrap preserves the command's cancellation and process-group behavior.
func (p Policy) Wrap(cmd *exec.Cmd) error {
	cmd.Env = append(p.Environment(), "PAGER=cat", "GIT_PAGER=cat", "GIT_TERMINAL_PROMPT=0")
	if !p.Enabled {
		return nil
	}
	root, err := filepath.EvalSymlinks(p.Root)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(root) {
		return fmt.Errorf("sandbox requires absolute workspace")
	}
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("sandbox requires macOS sandbox-exec on this platform")
	}
	profile := `(version 1)
 (deny default)
 (import "system.sb")
 (allow process-exec process-fork) (allow signal (target self))
 (allow file-map-executable sysctl-read mach-lookup file-read-metadata)
 (allow file-read* (subpath "/usr") (subpath "/bin") (subpath "/sbin") (subpath "/System") (subpath "/Library") (subpath "/private/etc") (subpath "/dev") (subpath "/opt/homebrew"))
 (allow file-read* file-write* (subpath (param "ROOT")) (literal "/dev/null"))
 (deny file-read* file-write* (regex #"(^|/)([.][eE][nN][vV]([.][^/]*)?|[.]ssh|[.]aws|[.]gnupg|[.]netrc|[.]npmrc|id_rsa|id_ed25519|credentials[.]json|[^/]+[.](pem|key|p12))(/|$)"))
 (deny file-write* (regex #"(^|/)[.]git(/|$)"))`
	if p.Network {
		profile += "\n(allow network*)"
	} else {
		profile += "\n(deny network*)"
	}
	cmd.Path = "/usr/bin/sandbox-exec"
	cmd.Args = append([]string{cmd.Path, "-D", "ROOT=" + root, "-p", profile}, cmd.Args...)
	return nil
}
