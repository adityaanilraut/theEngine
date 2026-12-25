package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/skills"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

func gitRun(dir, index string, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = dir
	cmd.Env = (protect.Policy{}).Environment()
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	var stderr bytes.Buffer
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w %s", args[0], err, stderr.String())
	}
	return out, nil
}

func treePath(id string) string {
	dir, _ := filepath.Abs(filepath.Join(config.HomeDir(), "worktrees", id))
	return dir
}

func (a *App) isolate(child *session.Session, sub *agent.Agent, scope toolScope) (string, error) {
	dir := treePath(child.ID)
	if child.WorktreeBase == "" {
		prefix, err := gitRun(child.Dir, "", nil, "rev-parse", "--show-prefix")
		if err != nil {
			return "", err
		}
		if len(bytes.TrimSpace(prefix)) != 0 {
			return "", errors.New("start theEngine at the Git repository root for isolation")
		}
		head, err := gitRun(child.Dir, "", nil, "rev-parse", "HEAD")
		if err != nil {
			return "", err
		}
		child.WorktreeBase = strings.TrimSpace(string(head))
		if _, err = gitRun(child.Dir, "", nil, "worktree", "add", "--detach", dir, child.WorktreeBase); err != nil {
			return "", err
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return "", err
	}
	files, err := tools.OpenIsolated(filepath.Join(config.HomeDir(), "undo", child.ID+".json"), dir)
	if err != nil {
		return "", err
	}
	sub.Files = files
	// Rebuild project-derived context from the checkout, including on resume.
	dirs := projectSkillDirs()
	if a.interactive {
		dirs = skillDirs()
	}
	for i, path := range dirs {
		if !filepath.IsAbs(path) {
			dirs[i] = filepath.Join(dir, path)
		}
	}
	catalog := skills.Load(dirs...)
	sub.Tools = slices.DeleteFunc(sub.Tools, func(t *tools.Tool) bool {
		return t.Name == "skill" || strings.HasPrefix(t.Name, "mcp__") || t.Name == "tool_search"
	})
	if tool := skills.Tool(catalog); len(catalog) > 0 && scope.includes(tool) {
		sub.Tools = append(sub.Tools, tool)
	}
	sub.Messages[0].Content = a.promptAt(true, scope.readonly, dir, catalog) + "\nWork only in this detached worktree. Leave changes for parent review."
	return dir, nil
}

// Stage into a disposable index so review never changes the agent's index.
func (a *App) treePatch(child *session.Session) ([]byte, error) {
	tmp, err := os.MkdirTemp("", "engine-index-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	index := filepath.Join(tmp, "index")
	dir := treePath(child.ID)
	if _, err = gitRun(dir, index, nil, "read-tree", child.WorktreeBase); err != nil {
		return nil, err
	}
	// Reject excluded files before Git stores their contents as objects.
	names, err := gitRun(dir, index, nil, "ls-files", "--modified", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, nil
	}
	root, err := filepath.EvalSymlinks(child.Dir)
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(string(names), "\x00") {
		if name == "" {
			continue
		}
		path, err := a.files.Resolve(name)
		if err != nil {
			return nil, err
		}
		if path != filepath.Join(root, name) {
			return nil, fmt.Errorf("indirect worktree target %q", name)
		}
	}
	if _, err = gitRun(dir, index, names, "--literal-pathspecs", "add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return nil, err
	}
	return gitRun(dir, index, nil, "diff", "--cached", "--binary", "--no-ext-diff", "--no-textconv", child.WorktreeBase, "--")
}

func (a *App) worktrees(arg string) error {
	if arg == "" {
		var list []string
		for _, child := range a.sess.Children() {
			if child.WorktreeBase != "" {
				if _, err := os.Stat(treePath(child.ID)); err == nil {
					list = append(list, child.ID+" "+treePath(child.ID))
				}
			}
		}
		if len(list) == 0 {
			return errors.New("no isolated agents")
		}
		a.ui.Log(strings.Join(list, "\n"))
		return nil
	}
	action, id, _ := strings.Cut(arg, " ")
	child, err := session.Load(id)
	if err != nil {
		return err
	}
	if child.ParentID != a.sess.ID || child.Dir != a.sess.Dir || child.WorktreeBase == "" {
		return errors.New("unknown isolated agent")
	}
	if err = child.Acquire(); err != nil {
		return err
	}
	defer child.Release()
	if action != "diff" && (a.sess.PlanMode || a.perm.Mode == permissions.ReadOnly || a.jobs.RunningAfter(0)) {
		return errors.New("wait for jobs and switch to writable mode")
	}
	if action == "discard" {
		_, err = gitRun(child.Dir, "", nil, "worktree", "remove", "--force", treePath(id))
		return err
	}
	patch, err := a.treePatch(child)
	if err != nil {
		return err
	}
	if len(patch) == 0 {
		return errors.New("no changes")
	}
	digest := sha256.Sum256(patch)
	switch action {
	case "diff":
		a.reviewedTree = id
		a.reviewedPatch = digest
		a.ui.Log(protect.Redact(string(patch)))
	case "apply":
		if a.reviewedTree != id || digest != a.reviewedPatch {
			return errors.New("review the current patch with /worktrees diff " + id)
		}
		if _, err = gitRun(child.Dir, "", patch, "apply", "--check", "-"); err != nil {
			return err
		}
		defer a.startCheckpoint(a.checkpointState())()
		if _, err = gitRun(child.Dir, "", patch, "apply", "-"); err != nil {
			return err
		}
		a.reviewedTree = ""
		a.agent.Verification = agent.Unchecked
		a.pendingContext = append(a.pendingContext, "Applied isolated agent "+id+". Re-read modified files.")
		a.refreshGitStatus()
		a.ui.Log("Applied " + id)
		_, err = gitRun(child.Dir, "", nil, "worktree", "remove", "--force", treePath(id))
		return errors.Join(err, a.save())
	default:
		return errors.New("usage: /worktrees [diff|apply|discard ID]")
	}
	return nil
}
