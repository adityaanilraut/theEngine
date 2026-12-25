package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

type checkpoint struct {
	Count             int
	Messages, History []llm.Message
	Todos             []tools.TodoItem
	Plan              string
	Files             tools.Delta
}

func (a *App) points() []string {
	files, _ := filepath.Glob(filepath.Join(config.HomeDir(), "checkpoints", a.sess.ID, "*.json"))
	slices.Reverse(files)
	return files
}

func (a *App) listCheckpoints() {
	paths := a.points()
	if len(paths) == 0 {
		a.ui.Log("No checkpoints")
		return
	}
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			a.ui.Error(err.Error())
			continue
		}
		// Only read the small header preceding the transcript.
		decoder := json.NewDecoder(f)
		var count int
		_, err = decoder.Token()
		if err == nil {
			_, err = decoder.Token()
		}
		if err == nil {
			err = decoder.Decode(&count)
		}
		f.Close()
		if err != nil {
			a.ui.Error(err.Error())
			continue
		}
		a.ui.Log(fmt.Sprintf("%s · %d changed file(s)", strings.TrimSuffix(filepath.Base(path), ".json"), count))
	}
}

func (a *App) checkpointState() checkpoint {
	return checkpoint{Messages: slices.Clone(a.agent.Messages), History: slices.Clone(a.sess.History), Todos: a.todos.Items(), Plan: a.sess.Plan}
}

func (a *App) startCheckpoint(c checkpoint) func() {
	return a.startFullCheckpoint(c, "")
}

func (a *App) startFullCheckpoint(c checkpoint, nativeRun string) func() {
	noop := func() {}
	if a.files == nil || a.sess.PlanMode || a.perm.Mode == permissions.ReadOnly {
		return noop
	}
	changes, err := a.files.StartCheckpoint(nativeRun, config.HomeDir())
	if err != nil {
		a.ui.Error("Checkpoint skipped: " + err.Error())
		return noop
	}
	return func() {
		delta, err := changes()
		if err != nil {
			a.ui.Error("Checkpoint skipped: " + err.Error())
			return
		}
		c.Files = delta
		a.saveCheckpoint(c)
	}
}

func (a *App) saveCheckpoint(c checkpoint) {
	c.Count = len(c.Files.Before)
	if c.Count == 0 {
		return
	}
	dir := filepath.Join(config.HomeDir(), "checkpoints", a.sess.ID)
	id := time.Now().Format("20060102-150405.000000000")
	data, err := json.Marshal(c)
	if err == nil {
		err = os.MkdirAll(dir, 0700)
	}
	if err == nil {
		err = tools.WriteFileAtomic(filepath.Join(dir, id+".json"), data, 0600, true)
	}
	if err != nil {
		a.ui.Error("Checkpoint failed: " + err.Error())
		return
	}
	files := a.points()
	for _, f := range files[min(len(files), 20):] {
		_ = os.Remove(f)
	}
}

func (a *App) rewind(arg string) error {
	fields := strings.Fields(arg)
	if len(fields) == 1 {
		fields = append(fields, "both")
	}
	if len(fields) != 2 || !slices.Contains([]string{"files", "chat", "both"}, fields[1]) {
		return errors.New("usage: /rewind ID [files|chat|both]")
	}
	if a.sess.PlanMode || a.perm.Mode == permissions.ReadOnly || a.jobs.RunningAfter(0) {
		return errors.New("rewind requires writable mode and no running jobs")
	}
	d := tools.Delta{Before: tools.Tree{}, After: tools.Tree{}}
	files := a.points()
	for i, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var c checkpoint
		if err = json.Unmarshal(data, &c); err != nil {
			return err
		}
		if fields[1] != "chat" {
			if err = d.Prepend(c.Files); err != nil {
				return err
			}
		}
		if filepath.Base(path) != fields[0]+".json" {
			continue
		}
		if fields[1] != "chat" {
			if err = a.files.Restore(d); err != nil {
				return err
			}
			a.agent.Verification = agent.Unchecked
			a.refreshGitStatus()
		}
		if fields[1] != "files" {
			a.agent.Messages = c.Messages
			a.sess.History = c.History
			a.sess.Plan = c.Plan
			a.todos.Set(c.Todos)
		}
		a.pendingContext = []string{"Checkpoint restored (" + fields[1] + "). Re-read files before editing."}
		if err = a.save(); err != nil {
			return err
		}
		if fields[1] != "chat" {
			for _, f := range files[:i+1] {
				if err = os.Remove(f); err != nil {
					return err
				}
			}
		}
		a.ui.Log("Restored " + fields[1] + " to before " + fields[0])
		return nil
	}
	return errors.New("unknown checkpoint")
}

// Preserve the conversation before input, but defer filesystem I/O until
// the first authorized mutation. Read-only turns need no directory scan.
func (a *App) watchMutations() func() {
	active := a.agent
	journal := active.Journal
	state := a.checkpointState()
	var mu sync.Mutex
	var nativeRun string
	var finish func()
	// A previous turn's pending check can run without another tool call.
	if active.Verify != nil && active.Verification.Pending() {
		finish = a.startCheckpoint(state)
	}
	active.Journal = func(e agent.ToolActivity) error {
		if journal != nil {
			if err := journal(e); err != nil {
				return err
			}
		}
		if e.State != agent.ToolRunning {
			return nil
		}
		// Parallel writers must agree on the capture mode before committing.
		mu.Lock()
		defer mu.Unlock()
		if finish != nil || a.sess.PlanMode || a.perm.Mode == permissions.ReadOnly {
			return nil
		}
		name := tools.CanonicalName(e.Name)
		if (name == "edit" || name == "write") && e.RunID != "" &&
			active.Files != nil && active.Files == a.files && active.Verify == nil &&
			(a.jobs == nil || !a.jobs.RunningAfter(0)) {
			nativeRun = e.RunID
			return nil
		}
		// Shell, writable delegates, verification and other unknown effects
		// need a full baseline, including any earlier edits in this run.
		finish = a.startFullCheckpoint(state, nativeRun)
		return nil
	}
	return func() {
		active.Journal = journal
		if finish != nil {
			finish()
		} else if nativeRun != "" {
			edits, err := a.files.NativeChanges(nativeRun, config.HomeDir())
			if err != nil {
				a.ui.Error("Checkpoint skipped: " + err.Error())
				return
			}
			state.Files = edits
			a.saveCheckpoint(state)
		}
	}
}
