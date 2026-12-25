package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/adityaanilraut/theEngine/internal/protect"
)

// Workspace belongs to one session. The history file is separate from the
// model transcript, so compaction cannot discard an undo point.
type Workspace struct {
	isolated           bool
	allowExternalReads bool
	roots              []string
	history            string
	mu                 sync.Mutex
	changes            []Change
}

// SetAllowExternalReads allows read-only tools (read, list_dir, glob, grep)
// to access non-sensitive paths outside the workspace roots.
func (w *Workspace) SetAllowExternalReads(allow bool) {
	if w != nil {
		w.allowExternalReads = allow
	}
}

func OpenWorkspace(history string, extra ...string) (*Workspace, error) {
	return openAt(history, ".", extra...)
}

func OpenIsolated(history, root string) (*Workspace, error) { return openAt(history, root) }

func openAt(history, root string, extra ...string) (*Workspace, error) {
	w := &Workspace{history: history, isolated: root != "."}
	for _, dir := range append([]string{root}, extra...) {
		path, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return nil, err
		}
		fi, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("workspace %q is not a directory", dir)
		}
		w.roots = append(w.roots, path)
	}
	if data, err := os.ReadFile(history); err == nil {
		if err = json.Unmarshal(data, &w.changes); err != nil {
			return nil, fmt.Errorf("read undo history: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return w, nil
}

// Resolve follows the deepest existing ancestor, including for new files.
// A broken symlink is not a missing directory.
func (w *Workspace) Resolve(name string) (string, error) {
	return w.resolve(name, false)
}

func (w *Workspace) resolve(name string, allowExternal bool) (string, error) {
	if !filepath.IsAbs(name) {
		name = filepath.Join(w.roots[0], name)
	}
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	base := abs
	for {
		_, err = os.Lstat(base)
		if err == nil {
			break
		}
		if !os.IsNotExist(err) || filepath.Dir(base) == base {
			return "", err
		}
		base = filepath.Dir(base)
	}
	real, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}
	tail, err := filepath.Rel(base, abs)
	if err != nil {
		return "", err
	}
	path := filepath.Join(real, tail)
	for _, root := range w.roots {
		rel, err := filepath.Rel(root, path)
		if err == nil && filepath.IsLocal(rel) {
			info, _ := os.Stat(path)
			if protect.Sensitive(rel) || ignorePaths(root)(path, info != nil && info.IsDir()) {
				return "", fmt.Errorf("protected workspace path: %s", rel)
			}
			return path, nil
		}
	}
	if allowExternal {
		if protect.Sensitive(path) {
			return "", fmt.Errorf("protected path: %s", name)
		}
		return path, nil
	}
	return "", fmt.Errorf("permission denied: %q is outside the workspace", name)
}

// Bind resolves the execution target before checking permission rules.
func (w *Workspace) Bind(call *PreparedCall) error {
	var args struct{ Path, Cwd string }
	canon := CanonicalName(call.Tool.Name)
	readOnly := false
	switch canon {
	case "read", "list_dir", "glob", "grep":
		readOnly = true
	case "write", "edit", "bash", "lsp":
	default:
		return nil
	}
	if err := json.Unmarshal(call.Args, &args); err != nil {
		return err
	}
	name := args.Path
	if canon == "bash" {
		name = args.Cwd
	}
	path, err := w.resolve(name, readOnly && w.allowExternalReads)
	if err != nil {
		return err
	}
	// Execute using the checked path, avoiding a second interpretation of
	// symlink/.. segments by the operating system.
	if name != "" || w.isolated {
		rel, e := filepath.Rel(w.roots[0], path)
		if e != nil || !filepath.IsLocal(rel) {
			rel = path
		}
		if call.Tool.MainArgKey == "path" {
			call.Resolved = filepath.ToSlash(rel)
		}
		if w.isolated {
			rel = path
		}
		if filepath.IsAbs(name) || name != rel {
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(call.Args, &raw); err != nil {
				return err
			}
			field := "path"
			if call.Tool.Name == "bash" {
				field = "cwd"
			}
			raw[field], _ = json.Marshal(rel)
			call.Args, _ = json.Marshal(raw)
		}
	}
	if canon == "read" {
		call.path = path
	}
	if canon == "write" || canon == "edit" {
		call.workspace = w
		call.path = path
	}
	return nil
}

// ReadVersions belongs to one agent. A child reading a file cannot refresh
// its parent's view of that file.
type ReadVersions struct{ files sync.Map }

func (v *ReadVersions) check(path string) error {
	if v == nil {
		return nil
	}
	previous, ok := v.files.Load(path)
	if !ok {
		return nil
	}
	before := previous.(os.FileInfo)
	now, err := os.Stat(path)
	if err != nil || !os.SameFile(before, now) || before.Size() != now.Size() || !before.ModTime().Equal(now.ModTime()) {
		return fmt.Errorf("%s changed since your last read; read it again before editing", path)
	}
	return nil
}

// Stage runs after deny rules and immediately before asking for approval.
func (call *PreparedCall) Stage(run string) error {
	if call.workspace != nil {
		c, err := stageFile(call.path, call.Args, strings.HasPrefix(call.Tool.Name, "edit"))
		// Validate the snapshot after staging, even when the old edit no longer matches.
		if stale := call.Versions.check(call.path); stale != nil {
			return stale
		}
		if err != nil {
			return err
		}
		c.Run = run
		call.change, call.Preview = c, c.diff(100)
	}
	return nil
}

type Change struct {
	Run           string
	Path          string
	Before, After []byte
	Mode          os.FileMode
	Created       bool
	message       string
}

func snapshot(path string) ([]byte, os.FileMode, bool, error) {
	fi, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil, 0644, true, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	if !fi.Mode().IsRegular() {
		return nil, 0, false, fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Size() > maxEditFileSize {
		return nil, 0, false, fmt.Errorf("file too large to edit (%d bytes)", fi.Size())
	}
	b, err := os.ReadFile(path)
	return b, fi.Mode().Perm(), false, err
}

func stageFile(path string, raw json.RawMessage, edit bool) (*Change, error) {
	before, mode, missing, err := snapshot(path)
	if err != nil {
		return nil, err
	}
	c := &Change{Path: path, Before: before, Mode: mode, Created: missing}
	if edit {
		if missing {
			return nil, os.ErrNotExist
		}
		if isBinary(before) {
			return nil, errors.New("binary file")
		}
		var in editInput
		if err = json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		content, msg, err := in.apply(string(before))
		if err != nil {
			return nil, err
		}
		c.After, c.message = []byte(content), msg
	} else {
		var in struct{ Content string }
		if err = json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		c.After = []byte(in.Content)
		c.message = fmt.Sprintf("wrote %d bytes to %s", len(c.After), path)
	}
	if len(c.After) > maxEditFileSize {
		return nil, errors.New("result exceeds 10 MiB file limit")
	}
	return c, nil
}

func (c Change) diff(limit int) string {
	header := "Modify "
	if c.Created {
		header = "Create "
	}
	return header + c.Path + "\n" + strings.Join(compactDiffLines(string(c.Before), string(c.After), limit), "\n")
}

func fileRunner(edit bool) func(context.Context, json.RawMessage) (string, error) {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var in struct{ Path string }
		if err := json.Unmarshal(raw, &in); err != nil {
			return "", err
		}
		unlock := lockPath(in.Path)
		defer unlock()
		if err := ctx.Err(); err != nil {
			return "", err
		}
		c, err := stageFile(in.Path, raw, edit)
		if err != nil {
			return "", err
		}
		return c.write(ctx)
	}
}

func (c Change) write(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := WriteFileAtomic(c.Path, c.After, c.Mode, false); err != nil {
		return "", err
	}
	for _, line := range compactDiffLines(string(c.Before), string(c.After), 20) {
		EmitUpdate(ctx, line)
	}
	return c.message, nil
}

func (w *Workspace) store(history []Change) error {
	data, err := json.Marshal(history)
	if err != nil {
		return err
	}
	if err = WriteFileAtomic(w.history, data, 0600, false); err != nil {
		return err
	}
	w.changes = history
	return nil
}

func (w *Workspace) commit(ctx context.Context, c *Change) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	unlock := lockPath(c.Path)
	defer unlock()
	if path, err := w.Resolve(c.Path); err != nil || path != c.Path {
		return "", errors.New("workspace path changed during approval")
	}
	current, mode, missing, err := snapshot(c.Path)
	if err != nil {
		return "", err
	}
	if missing != c.Created || mode != c.Mode || !bytes.Equal(current, c.Before) {
		return "", errors.New("file changed during approval, read it again")
	}
	if !missing && bytes.Equal(current, c.After) {
		return "unchanged", nil
	}
	// Store the preimage before writing. Undo checks the postimage even
	// after a crash, never silently overwriting an unrelated modification.
	old := w.changes
	history := slices.Clone(old)
	for i := len(history) - 1; i >= 0 && history[i].Run == c.Run; i-- {
		prev := history[i]
		if prev.Path != c.Path {
			continue
		}
		if !missing && bytes.Equal(prev.After, c.Before) && prev.Mode == mode {
			history = slices.Delete(history, i, i+1)
			merged := *c
			merged.Before, merged.Created = prev.Before, prev.Created
			history = append(history, merged)
			return w.apply(ctx, c, old, history)
		}
		break
	}
	return w.apply(ctx, c, old, append(history, *c))
}

func (w *Workspace) apply(ctx context.Context, c *Change, old, history []Change) (string, error) {
	size := 0
	for i := len(history) - 1; i >= 0; i-- {
		size += len(history[i].Before) + len(history[i].After)
		if size > 32<<20 || len(history)-i > 100 {
			if history[i].Run == c.Run {
				return "", errors.New("undo capacity reached for this turn")
			}
			cut := i + 1
			for cut < len(history) && history[cut].Run == history[i].Run {
				cut++
			}
			history = slices.Clone(history[cut:])
			break
		}
	}
	if err := w.store(history); err != nil {
		return "", err
	}
	msg, err := c.write(ctx)
	if err != nil {
		return "", errors.Join(err, w.store(old))
	}
	return msg, nil
}

// Review selects the latest native change group or the last change for a
// given path. Preflight the entire group before restoring any file.
func (w *Workspace) Review(name string, undo bool) (string, error) {
	out, err := w.review(name, undo, 100)
	if errors.Is(err, errNoChanges) {
		return err.Error(), nil
	}
	return out, err
}

var errNoChanges = errors.New("No recorded file changes")

// FullDiff returns all lines in the latest native change group for copying.
func (w *Workspace) FullDiff() (string, error) {
	return w.review("", false, math.MaxInt)
}

func (w *Workspace) review(name string, undo bool, limit int) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	path := ""
	if name != "" {
		var err error
		path, err = w.Resolve(name)
		if err != nil {
			return "", err
		}
	}
	var selected []Change
	var diffs []string
	for _, c := range slices.Backward(w.changes) {
		if path != "" && c.Path != path {
			continue
		}
		if len(selected) > 0 && selected[0].Run != c.Run {
			break
		}
		selected = append(selected, c)
		if !undo {
			diffs = append(diffs, c.diff(limit))
		}
		if name != "" {
			break
		}
	}
	if len(selected) == 0 {
		return "", errNoChanges
	}
	if !undo {
		return strings.Join(diffs, "\n"), nil
	}
	seen := map[string]bool{}
	for _, c := range selected {
		if resolved, err := w.Resolve(c.Path); err != nil || resolved != c.Path {
			return "", errors.New("undo path is no longer in the workspace")
		}
		data, mode, missing, err := snapshot(c.Path)
		if err != nil || missing || mode != c.Mode || !bytes.Equal(data, c.After) || seen[c.Path] {
			return "", fmt.Errorf("cannot undo %s: file changed outside this edit", c.Path)
		}
		seen[c.Path] = true
	}
	remaining := slices.Clone(w.changes)
	for _, c := range selected {
		var err error
		if c.Created {
			err = os.Remove(c.Path)
		} else {
			err = WriteFileAtomic(c.Path, c.Before, c.Mode, false)
		}
		if err != nil {
			if len(remaining) != len(w.changes) {
				_ = w.store(remaining)
			}
			return "", err
		}
		for i, v := range slices.Backward(remaining) {
			if v.Path == c.Path {
				remaining = slices.Delete(remaining, i, i+1)
				break
			}
		}
	}
	if err := w.store(remaining); err != nil {
		return "", err
	}
	return fmt.Sprintf("Restored %d file(s)", len(selected)), nil
}

// ChangeStats counts the files and lines represented in the native diff for a run.
func (w *Workspace) ChangeStats(run string) (files, added, removed int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	seen := make(map[string]bool)
	for _, c := range w.changes {
		if c.Run != run {
			continue
		}
		_, _, start, oldEnd, newEnd := diffBounds(string(c.Before), string(c.After))
		if !c.Created && oldEnd == start && newEnd == start {
			continue
		}
		seen[c.Path] = true
		added += newEnd - start
		removed += oldEnd - start
	}
	return len(seen), added, removed
}
