package agent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

// This classifier controls an advisory reminder only. Required checks use exact
// command and workspace matches, never guesses based on an executable name.
func checkCommand(cmd string) bool {
	found := false
	for part := range strings.SplitSeq(cmd, "&&") {
		if strings.ContainsAny(part, ";&|\n\r`$<>") {
			return false
		}
		args := strings.Fields(part)
		if len(args) == 0 || slices.Contains(args, "--help") || slices.Contains(args, "--version") {
			return false
		}
		if len(args) >= 3 && (args[0] == "python" || args[0] == "python3") && args[1] == "-m" {
			if !slices.Contains([]string{"pytest", "unittest", "ruff", "mypy", "py_compile"}, args[2]) {
				return false
			}
			args = args[2:]
		}
		switch args[0] {
		case "pytest", "unittest", "jest", "vitest", "ruff", "mypy", "py_compile", "eslint", "tsc", "ctest", "golangci-lint":
			found = true
		case "git":
			if len(args) < 3 || args[1] != "diff" || !slices.Contains(args, "--check") {
				return false
			}
		default:
			if len(args) < 2 {
				return false
			}
			switch args[0] + " " + args[1] {
			case "go test", "go vet", "go build", "cargo test", "cargo check", "cargo build", "cargo clippy",
				"dotnet test", "dotnet build", "mvn test", "./gradlew test", "gradle test", "node --test",
				"nginx -t", "openssl verify":
				found = true
			default:
				if !slices.Contains([]string{"make", "npm", "yarn", "pnpm", "bun"}, args[0]) {
					return false
				}
				target := args[1]
				if args[0] != "make" && target == "run" && len(args) >= 3 {
					target = args[2]
				}
				if !slices.Contains([]string{"test", "build", "check", "lint", "typecheck", "verify"}, target) {
					return false
				}
				found = true
			}
		}
	}
	return found
}

type shellCall struct {
	Command, Cwd string
	Background   bool
}

func (t *turnTracker) observe(ctxRoot string, r ToolResult, p *tools.PreparedCall) {
	name := tools.CanonicalName(r.Activity.Name)
	if r.Effects.Unknown || len(r.Effects.Changed) > 0 {
		t.inspections = nil
		t.checked = false
		if name != "bash" {
			t.rootCommands = nil
		}
	}
	if p == nil {
		return
	}
	if name == "task" && p.MayWrite && r.Activity.Child != nil && r.Activity.Child.RunID == "" && r.Err == nil {
		// A background child may still be writing to this workspace.
		t.background = true
		t.rootCommands = nil
		t.checked = false
	}
	if name == "bash" {
		var call shellCall
		if json.Unmarshal(p.Args, &call) != nil || !r.Effects.Unknown {
			return
		}
		if call.Background {
			t.background = true
			t.rootCommands = nil
			return
		}
		cmd := strings.TrimSpace(call.Command)
		atRoot := call.Cwd == "" || call.Cwd == "." || (ctxRoot != "" && filepath.Clean(call.Cwd) == filepath.Clean(ctxRoot))
		if atRoot && r.Err == nil && !t.background {
			t.rootCommands = append(t.rootCommands, call.Command)
		} else {
			t.rootCommands = nil
		}
		if r.Err != nil && strings.Contains(r.Err.Error(), "exit status 127") {
			t.hint = missingCommandHint(cmd)
		}
		if !checkCommand(cmd) {
			return
		}
		key := call.Cwd + "\x00" + cmd
		if atRoot {
			key = cmd
		}
		if r.Err != nil {
			if t.failures == nil {
				t.failures = make(map[string]string)
			}
			t.failures[key] = textutil.OneLine(protect.Redact(cmd), 160)
		} else {
			delete(t.failures, key)
			t.checked = true
		}
		return
	}
	if r.Err != nil || len(r.Images) > 0 || strings.HasPrefix(r.Activity.Output, "Duplicate request skipped.") {
		return
	}
	switch name {
	case "read", "grep", "glob", "list_dir":
		if t.inspections == nil {
			t.inspections = make(map[[32]byte]int)
		}
		key := sha256.Sum256([]byte(name + "\x00" + string(p.Args) + "\x00" + r.Activity.Output))
		t.inspections[key]++
		if t.inspections[key] == 2 {
			switch r.Activity.Output {
			case "no matches", "no files found":
				t.hint = "This search is still empty. Broaden the pattern, check the path or remove a filter."
			default:
				t.hint = fmt.Sprintf("Identical %s result. Use the existing output or narrow the next request to the missing detail.", name)
			}
		}
	}
}

func (t *turnTracker) failureSummary() string {
	var commands []string
	for _, cmd := range t.failures {
		commands = append(commands, cmd)
	}
	slices.Sort(commands)
	return textutil.Clip(strings.Join(commands, ", "), 480)
}

func missingCommandHint(cmd string) string {
	fields := strings.Fields(cmd)
	if len(fields) > 0 {
		alternative := map[string]string{"python": "python3", "python3": "python", "pip": "pip3", "rg": "grep"}[fields[0]]
		if alternative != "" {
			_, missing := exec.LookPath(fields[0])
			if _, err := exec.LookPath(alternative); missing != nil && err == nil {
				return "Command unavailable. " + alternative + " is on PATH. Check its arguments before using it."
			}
		}
	}
	return "Check the missing executable against the available runtimes and the project setup before retrying."
}
