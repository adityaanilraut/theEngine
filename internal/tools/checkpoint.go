package tools

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/adityaanilraut/theEngine/internal/protect"
)

type ImageFile struct {
	Data []byte
	Mode fs.FileMode
}

type Tree map[string]*ImageFile
type Delta struct{ Before, After Tree }

func equalFile(a, b *ImageFile) bool {
	return a == b || a != nil && b != nil && a.Mode == b.Mode && bytes.Equal(a.Data, b.Data)
}

// Use the same exclusions for a directory walk and a single committed path.
type checkpointFilter struct {
	root, exclude string
	blocked       func(string, bool) bool
	git           *gitignoreMatcher
}

func newCheckpointFilter(root, exclude string) checkpointFilter {
	if resolved, err := filepath.EvalSymlinks(exclude); err == nil {
		exclude, _ = filepath.Abs(resolved)
	}
	git := newGitignoreMatcher(root)
	git.loadDir(root, "")
	return checkpointFilter{root, exclude, ignorePaths(root), git}
}

func (f checkpointFilter) skip(path, rel string, dir bool) bool {
	name := filepath.Base(path)
	slash := filepath.ToSlash(rel)
	if path == f.exclude || protect.Sensitive(rel) || f.blocked(path, dir) || f.git.ignored(slash, dir) || vcsDirs[name] || dir && skipDirs[name] {
		return true
	}
	if dir {
		f.git.loadDir(path, slash)
	}
	return false
}

func (f checkpointFilter) includes(rel string) bool {
	// A negated file pattern cannot reopen an excluded parent directory.
	for i, c := range rel {
		if c == filepath.Separator && f.skip(filepath.Join(f.root, rel[:i]), rel[:i], true) {
			return false
		}
	}
	return !f.skip(filepath.Join(f.root, rel), rel, false)
}

var errIgnoreChanged = errors.New("ignore rules changed")

func ignoreRuleFile(path string) bool {
	base := filepath.Base(path)
	return base == ".gitignore" || base == ".theengineignore"
}

// NativeChanges reuses the immutable images from successful workspace commits.
// The journal's display target may be redacted or refer to a symlink.
func (w *Workspace) NativeChanges(run, exclude string) (Delta, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f := newCheckpointFilter(w.roots[0], exclude)
	d := Delta{Tree{}, Tree{}}
	for _, c := range w.changes {
		if c.Run != run {
			continue
		}
		rel, err := filepath.Rel(f.root, c.Path)
		if err != nil || !filepath.IsLocal(rel) {
			continue // Extra workspace root.
		}
		var before *ImageFile
		if !c.Created {
			before = &ImageFile{c.Before, c.Mode}
		}
		after := &ImageFile{c.After, c.Mode}
		// Rules can even hide themselves. Check before applying exclusions.
		if ignoreRuleFile(rel) && !equalFile(before, after) {
			return Delta{}, errIgnoreChanged
		}
		if !f.includes(rel) {
			continue
		}
		if prev, ok := d.After[rel]; ok {
			if !equalFile(prev, before) {
				return Delta{}, fmt.Errorf("intervening edit to %s", rel)
			}
			before = d.Before[rel]
		}
		d.Before[rel], d.After[rel] = before, after
	}
	return Changes(d.Before, d.After), nil
}

// StartCheckpoint captures the baseline before an operation with unknown
// effects. If native edits already ran, undo them in memory, never on disk.
func (w *Workspace) StartCheckpoint(run, exclude string) (func() (Delta, error), error) {
	before, err := w.capture(exclude, true)
	if err != nil {
		return nil, err
	}
	if run != "" {
		edits, err := w.NativeChanges(run, exclude)
		if err != nil {
			return nil, err
		}
		for path, original := range edits.Before {
			if !equalFile(before[path], edits.After[path]) {
				return nil, fmt.Errorf("intervening edit to %s", path)
			}
			if original == nil {
				delete(before, path)
			} else {
				before[path] = original
			}
		}
	}
	return func() (Delta, error) {
		after, err := w.capture(exclude, true)
		if err != nil {
			return Delta{}, err
		}
		d := Changes(before, after)
		// Newly visible files may have existed before the rule changed.
		for path := range d.Before {
			if ignoreRuleFile(path) {
				return Delta{}, errIgnoreChanged
			}
		}
		return d, nil
	}, nil
}

func (w *Workspace) Capture(exclude string) (Tree, error) {
	return w.capture(exclude, false)
}

func (w *Workspace) capture(exclude string, watchRules bool) (Tree, error) {
	root := w.roots[0]
	filter := newCheckpointFilter(root, exclude)
	tree := Tree{}
	var size int64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if filter.skip(path, rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			// Ignore files can exclude themselves. Compare them in memory
			// for full checkpoints, without ever persisting their contents.
			if !watchRules || !ignoreRuleFile(rel) {
				return nil
			}
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		size += info.Size()
		if size > 64<<20 || len(tree) >= 20000 {
			return errors.New("checkpoint limit exceeded (64 MiB or 20,000 files)")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		tree[rel] = &ImageFile{data, info.Mode().Perm()}
		return nil
	})
	return tree, err
}

// Record only paths changed during this turn, including creates and deletes.
func Changes(before, after Tree) Delta {
	d := Delta{Tree{}, Tree{}}
	for path, b := range before {
		if !equalFile(b, after[path]) {
			d.Before[path], d.After[path] = b, after[path]
		}
	}
	for path, a := range after {
		if before[path] == nil {
			d.Before[path], d.After[path] = nil, a
		}
	}
	return d
}

// Combine newest first. A gap between turns indicates an external edit.
func (d *Delta) Prepend(older Delta) error {
	for path, b := range older.Before {
		if expected, ok := d.Before[path]; ok {
			if !equalFile(expected, older.After[path]) {
				return fmt.Errorf("intervening edit to %s", path)
			}
		} else {
			d.After[path] = older.After[path]
		}
		d.Before[path] = b
	}
	return nil
}

func (w *Workspace) Restore(d Delta) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	paths := map[string]string{}
	for name, want := range d.After {
		if equalFile(want, d.Before[name]) {
			continue
		}
		path, err := w.Resolve(name)
		if err != nil || !filepath.IsLocal(name) || path != filepath.Join(w.roots[0], name) {
			return fmt.Errorf("unsafe restore path %s", name)
		}
		paths[name] = path
		info, err := os.Lstat(path)
		if os.IsNotExist(err) && want == nil {
			continue
		}
		if err != nil || want == nil || !info.Mode().IsRegular() || info.Mode().Perm() != want.Mode {
			return fmt.Errorf("file changed since checkpoint: %s", name)
		}
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(data, want.Data) {
			return fmt.Errorf("file changed since checkpoint: %s", name)
		}
	}
	apply := func(name string, f *ImageFile) error {
		path := paths[name]
		if f == nil {
			return os.Remove(path)
		}
		if err := WriteFileAtomic(path, f.Data, f.Mode, true); err != nil {
			return err
		}
		return os.Chmod(path, f.Mode)
	}
	var done []string
	for name := range paths {
		if err := apply(name, d.Before[name]); err != nil {
			for _, n := range done {
				err = errors.Join(err, apply(n, d.After[n]))
			}
			return err
		}
		done = append(done, name)
	}
	return nil
}
