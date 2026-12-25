package app

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// repositoryStatus returns the branch, dirty flag and paths relative to dir.
func repositoryStatus(dir string) (branch string, dirty bool, modified []string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return repositoryStatusContext(ctx, dir)
}

func repositoryStatusContext(ctx context.Context, dir string) (branch string, dirty bool, modified []string) {
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		return string(out), err
	}
	// Porcelain v2 has stable headers even on unborn branches and in
	// non-English locales. The first non-header record means dirty.
	out, err := git("--no-optional-locks", "-c", "core.fsmonitor=false", "status", "--porcelain=v2", "--branch", "-z")
	if err != nil {
		return "", false, nil
	}
	var skipOriginal bool
	for line := range strings.SplitSeq(out, "\x00") {
		if skipOriginal {
			skipOriginal = false
			continue
		}
		if head, ok := strings.CutPrefix(line, "# branch.head "); ok {
			branch = head
		} else if line != "" && !strings.HasPrefix(line, "# ") {
			dirty = true
			fields := 2
			switch line[0] {
			case '1':
				fields = 9
			case '2':
				fields, skipOriginal = 10, true
			case 'u':
				fields = 11
			}
			if parts := strings.SplitN(line, " ", fields); len(parts) == fields {
				modified = append(modified, parts[fields-1])
			}
		}
	}
	if branch == "(detached)" {
		branch = "HEAD"
		if rev, err := git("rev-parse", "--short", "HEAD"); err == nil {
			branch = strings.TrimSpace(rev)
		}
	}
	if dirty {
		prefix, err := git("rev-parse", "--show-prefix")
		if err != nil {
			return branch, dirty, nil
		}
		prefix = strings.TrimSuffix(prefix, "\n")
		paths := modified[:0]
		for _, path := range modified {
			if rel, ok := strings.CutPrefix(path, prefix); ok {
				paths = append(paths, filepath.FromSlash(rel))
			}
		}
		modified = paths
	}
	return
}

func (app *App) refreshGitStatus() {
	if view, ok := app.workspace.(interface {
		RefreshGit(func() (string, bool, []string))
	}); ok {
		dir := app.sess.Dir
		view.RefreshGit(func() (string, bool, []string) { return repositoryStatus(dir) })
	}
}
