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

func (w *Workspace) Capture(exclude string) (Tree, error) {
	if resolved, err := filepath.EvalSymlinks(exclude); err == nil {
		exclude, _ = filepath.Abs(resolved)
	}
	root := w.roots[0]
	blocked := ignorePaths(root)
	gi := newGitignoreMatcher(root)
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
			gi.loadDir(root, "")
			return nil
		}
		slash := filepath.ToSlash(rel)
		if path == exclude || protect.Sensitive(rel) || blocked(path, d.IsDir()) || gi.ignored(slash, d.IsDir()) || vcsDirs[d.Name()] || d.IsDir() && skipDirs[d.Name()] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			gi.loadDir(path, slash)
			return nil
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
