package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestNativeCheckpointMatchesWalk(t *testing.T) {
	root, extra := t.TempDir(), t.TempDir()
	home := filepath.Join(root, "state")
	w, err := openAt(filepath.Join(home, "undo.json"), root, extra)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		".gitignore":     "ignored/\n*.log\n",
		"pkg/.gitignore": "tmp/\n!kept.log\n",
		"pkg/actual":     "original", "unchanged": "original",
	} {
		if err := WriteFileAtomic(filepath.Join(root, name), []byte(content), 0700, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("actual", filepath.Join(root, "pkg", "alias")); err != nil {
		t.Skip(err)
	}
	put := func(run, name, value string) {
		t.Helper()
		path, err := w.Resolve(name)
		if err != nil {
			t.Fatal(err)
		}
		c, err := stageFile(path, []byte(fmt.Sprintf(`{"content":%q}`, value)), false)
		if err != nil {
			t.Fatal(err)
		}
		c.Run = run
		if _, err := w.commit(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	put("previous", "unrelated", "stay")
	before, err := w.Capture(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"pkg/alias", "pkg/kept.log", "new/file", "unchanged",
		"ignored/sub/file", "pkg/tmp/data", "elsewhere/info.log",
		".git/config", "node_modules/sub/file", "state/private", filepath.Join(extra, "other"),
	} {
		put("run", name, "middle")
	}
	put("run", "pkg/actual", "last")
	put("run", "unchanged", "original")
	after, err := w.Capture(home)
	if err != nil {
		t.Fatal(err)
	}
	got, err := w.NativeChanges("run", home)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Before) != 3 || !reflect.DeepEqual(got, Changes(before, after)) {
		t.Fatalf("native %v, full %v", got, Changes(before, after))
	}
	finish, err := w.StartCheckpoint("run", home)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := finish()
	if err != nil || !reflect.DeepEqual(baseline, got) {
		t.Fatalf("promoted baseline %v, want %v, error %v", baseline, got, err)
	}
	put("manual", "pkg/actual", "user")
	if _, err := w.StartCheckpoint("run", home); err == nil {
		t.Fatal("adopted external edit into baseline")
	}
	put("run", "pkg/actual", "newer")
	if _, err := w.NativeChanges("run", home); err == nil {
		t.Fatal("lost intervening edit")
	}
}

func BenchmarkCheckpointSingleEdit(b *testing.B) {
	root, home := b.TempDir(), b.TempDir()
	w, err := openAt(filepath.Join(home, "undo.json"), root)
	if err != nil {
		b.Fatal(err)
	}
	data := make([]byte, 4096)
	for i := range 512 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprint(i)), data, 0600); err != nil {
			b.Fatal(err)
		}
	}
	// Isolate checkpoint overhead. The native writer has already recorded
	// the edit in both cases; only the full strategy needs two scans.
	w.changes = []Change{{Run: "turn", Path: filepath.Join(w.roots[0], "0"), Before: []byte("old"), After: data, Mode: 0600}}
	b.Run("native", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			got, err := w.NativeChanges("turn", home)
			if err != nil || len(got.Before) != 1 {
				b.Fatal(got, err)
			}
		}
	})
	b.Run("full", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			before, err := w.Capture(home)
			if err != nil {
				b.Fatal(err)
			}
			before["0"] = &ImageFile{[]byte("old"), 0600}
			after, err := w.Capture(home)
			if err != nil || len(Changes(before, after).Before) != 1 {
				b.Fatal(err)
			}
		}
	})
}

func TestCheckpointHiddenIgnoreChange(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	w, err := openAt(filepath.Join(home, "undo.json"), root)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{".gitignore", ".theengineignore"} {
		t.Run(rule, func(t *testing.T) {
			path := filepath.Join(root, rule)
			if err := os.WriteFile(path, []byte(rule+"\nprivate\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "private"), []byte("user"), 0600); err != nil {
				t.Fatal(err)
			}
			finish, err := w.StartCheckpoint("", home)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(rule+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := finish(); err != errIgnoreChanged {
				t.Fatalf("newly visible private file could be deleted on rewind: %v", err)
			}
		})
	}
}
