package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

// A child reports observed effects even if a later step failed.
type Effects struct {
	Changed []string
	Unknown bool
}

type TaskResult struct {
	writer  <-chan error
	RunID   string
	Outcome Outcome
	Usage   UsageStats
	Effects Effects
}

type taskKey struct{}

// TrackWriter joins shared-workspace children at the next verification boundary.
// The worker publishes one result even when its caller has been cancelled.
func TrackWriter(ctx context.Context, done <-chan error) {
	if dst, ok := ctx.Value(taskKey{}).(*TaskResult); ok {
		dst.writer = done
		dst.Effects.Unknown = true
	}
}

func (a *Agent) ReportTask(ctx context.Context, err error) TaskResult {
	return a.reportTask(ctx, err, a.effects)
}

// ReportIsolatedTask keeps unmerged file effects out of parent verification.
func (a *Agent) ReportIsolatedTask(ctx context.Context, err error) TaskResult {
	return a.reportTask(ctx, err, Effects{})
}

func (a *Agent) reportTask(ctx context.Context, err error, effects Effects) TaskResult {
	result := TaskResult{RunID: a.runID, Outcome: outcomeFor(err), Usage: a.Stats(), Effects: effects}
	if dst, ok := ctx.Value(taskKey{}).(*TaskResult); ok {
		*dst = result
	}
	return result
}

type invocation struct {
	call     llm.ToolCall
	prepared *tools.PreparedCall
	err      error
}

func (a *Agent) prepare(call llm.ToolCall, truncated bool) invocation {
	in := invocation{call: call}
	t := a.tool(call.Function.Name)
	switch {
	case truncated:
		in.err = errors.New("tool call skipped: response truncated at max_tokens; use smaller arguments or split the change")
	case t == nil:
		in.err = fmt.Errorf("unknown tool %s", call.Function.Name)
	default:
		in.prepared, in.err = t.Prepare(json.RawMessage(call.Function.Arguments))
	}
	return in
}

type ToolResult struct {
	Activity   ToolActivity
	Images     []tools.ImageAttachment
	Effects    Effects
	Err        error
	journalErr error
}

// runTools is the only writer of conversation state. Workers may finish out
// of order, but the model and change tracker always see call order.
func (a *Agent) runTools(ctx context.Context, calls []llm.ToolCall, truncated bool, tracker *turnTracker) ([]llm.Message, []tools.ImageAttachment, error) {
	const parallelism = 4
	batch := make([]invocation, len(calls))
	results := make([]ToolResult, len(calls))
	for i, call := range calls {
		batch[i] = a.prepare(call, truncated)
	}
	concurrent := func(i int) bool {
		return batch[i].prepared != nil && batch[i].prepared.Concurrent && !batch[i].prepared.MayWrite
	}
	canParallelWrite := a.Perm == nil || a.Perm.Mode == permissions.Allow
	parallelFileWrite := func(i int) (string, bool) {
		if !canParallelWrite || batch[i].prepared == nil {
			return "", false
		}
		canon := tools.CanonicalName(batch[i].prepared.Tool.Name)
		if canon != "edit" && canon != "write" {
			return "", false
		}
		target := batch[i].prepared.Target
		if target == "" {
			return "", false
		}
		return filepath.Clean(target), true
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	execute := func(i int) {
		results[i] = a.execute(ctx, batch[i])
		if results[i].journalErr != nil {
			cancel()
		}
	}
	for i := 0; i < len(batch); {
		if target, ok := parallelFileWrite(i); ok {
			seenPaths := map[string]bool{target: true}
			j := i + 1
			for j < len(batch) {
				nextTarget, nextOK := parallelFileWrite(j)
				if !nextOK || seenPaths[nextTarget] {
					break
				}
				seenPaths[nextTarget] = true
				j++
			}
			if j == i+1 {
				execute(i)
			} else {
				var wg sync.WaitGroup
				for k := i; k < min(j, i+parallelism); k++ {
					wg.Go(func() {
						for n := k; n < j; n += parallelism {
							execute(n)
						}
					})
				}
				wg.Wait()
			}
			i = j
			continue
		}
		if !concurrent(i) {
			execute(i)
			i++
			continue
		}
		j := i + 1
		for j < len(batch) && concurrent(j) {
			j++
		}
		// Coalesce identical inspections only within this read-only group.
		// A write, a new model step or a new turn always gets a fresh read.
		seen := make(map[llm.FunctionCall]int)
		for n := i; n < j; n++ {
			p := batch[n].prepared
			switch tools.CanonicalName(p.Tool.Name) {
			case "read", "grep", "glob", "list_dir":
				key := calls[n].Function
				if first, ok := seen[key]; ok {
					results[n].Activity = ToolActivity{
						CallID: calls[n].ID, Name: p.Tool.Name, State: ToolDone,
						Output: fmt.Sprintf("Duplicate request skipped. See result for call %s in this batch.", calls[first].ID),
					}
				} else {
					seen[key] = n
				}
			}
		}
		var wg sync.WaitGroup
		for k := i; k < min(j, i+parallelism); k++ {
			wg.Go(func() {
				for n := k; n < j; n += parallelism {
					if results[n].Activity.State == "" {
						execute(n)
					}
				}
			})
		}
		wg.Wait()
		i = j
	}
	messages := make([]llm.Message, len(results))
	var images []tools.ImageAttachment
	var journalErr error
	tracker.verifyBatch = false
	for i, r := range results {
		e := r.Activity
		messages[i] = llm.Message{Role: "tool", ToolCallID: e.CallID, Content: e.Output}
		images = append(images, r.Images...)
		if r.journalErr != nil {
			journalErr = errors.Join(journalErr, r.journalErr)
		}
		if r.Effects.Unknown || len(r.Effects.Changed) > 0 {
			a.Verification = Unchecked
		}
		if p := batch[i].prepared; p != nil && p.Verify && len(r.Effects.Changed) > 0 {
			tracker.verifyBatch = true
		}
		if child := e.Child; child != nil && child.writer != nil {
			a.writers = append(a.writers, child.writer)
		}
		tracker.record(r, batch[i].prepared, protect.From(ctx).Root)
		if e.Name == "tool_search" && r.Err == nil {
			// The previous prompt usage excludes newly discovered schemas.
			a.usageAt = 0
		}
		if tools.CanonicalName(e.Name) == "read" {
			a.recordFileAccess(e.Name, e.Target, r.Err)
		}
		for _, path := range r.Effects.Changed {
			a.recordFileAccess("write", path, nil)
		}
	}
	return messages, images, journalErr
}

func (a *Agent) execute(ctx context.Context, in invocation) (r ToolResult) {
	p := in.prepared
	target := ""
	if p != nil {
		target = protect.Redact(p.Target)
	}
	entry := NewToolActivity(in.call.Function.Name, target)
	entry.RunID, entry.PromptID, entry.CallID, entry.Step = a.runID, a.promptID, in.call.ID, a.step
	entry.Key = fmt.Sprintf("%s/%d/%s", a.runID, a.step, in.call.ID)
	r.Activity = entry
	a.emit(Event{Kind: ToolEvent, Tool: entry})
	log := a.log
	if a.ToolDisplay {
		log = func(string) {}
	}
	label := strings.TrimSpace(entry.Name + " " + textutil.OneLine(target, 120))
	defer func() {
		e := &r.Activity
		switch {
		case errors.Is(r.Err, context.Canceled):
			e.State = ToolStopped
		case e.State == ToolDenied:
		case r.Err != nil:
			e.State = ToolFailed
		default:
			e.State = ToolDone
		}
		if r.Err != nil {
			log(fmt.Sprintf("  ✗ %s (%s): %s", label, e.Duration, textutil.OneLine(protect.Redact(r.Err.Error()), 120)))
			e.Output = strings.TrimSpace(e.Output + "\nerror: " + r.Err.Error())
		} else if a.Verbose {
			log(fmt.Sprintf("  ✓ %s (%s, %dB)", label, e.Duration, len(e.Output)))
		}
		rawOutput := e.Output
		redacted := protect.Redact(rawOutput)
		e.Output = textutil.Truncate(redacted, tools.MaxOutput)
		if redacted != rawOutput && tools.CanonicalName(e.Name) != "bash" {
			e.Output += "\n[engine: output contains [REDACTED] secret values; exact-match edit on redacted lines will not match the file on disk]"
		}
		if a.Journal != nil && r.journalErr == nil {
			r.journalErr = a.Journal(*e)
		}
		a.emit(Event{Kind: ToolEvent, Tool: *e})
	}()
	if r.Err = ctx.Err(); r.Err != nil {
		return
	}
	if r.Err = in.err; r.Err != nil {
		return
	}
	if a.Files != nil {
		p.Versions = &a.versions
		if r.Err = a.Files.Bind(p); r.Err != nil {
			return
		}
	}
	log("▸ " + label)
	if a.Perm != nil {
		if r.Err = a.Perm.Authorize(ctx, p, a.runID); r.Err != nil {
			r.Activity.State = ToolDenied
			return
		}
	} else if r.Err = p.Stage(a.runID); r.Err != nil {
		return
	}
	if r.Err = ctx.Err(); r.Err != nil {
		return
	}
	if p.MayWrite && a.Journal != nil {
		if err := a.Journal(entry); err != nil {
			r.Err = err
			r.journalErr = err
			return
		}
	}
	if r.Err = ctx.Err(); r.Err != nil {
		return
	}
	var mu sync.Mutex
	var diff strings.Builder
	canon := tools.CanonicalName(entry.Name)
	ctx = tools.WithUpdate(ctx, func(line string) {
		line = protect.Redact(line)
		if canon == "edit" || canon == "write" {
			mu.Lock()
			if diff.Len() < tools.MaxOutput {
				diff.WriteString(line)
				diff.WriteByte('\n')
			}
			mu.Unlock()
		}
		update := entry
		update.Update = line
		a.emit(Event{Kind: ToolEvent, Tool: update})
		log("  │ " + line)
	})
	var attached []tools.ImageAttachment
	ctx = tools.WithImageCollector(ctx, func(img tools.ImageAttachment) {
		mu.Lock()
		defer mu.Unlock()
		attached = append(attached, img)
	})
	if entry.Name == "task" {
		r.Activity.Child = &TaskResult{}
		ctx = context.WithValue(ctx, taskKey{}, r.Activity.Child)
	}
	start := time.Now()
	r.Activity.Output, r.Err = p.Run(ctx)
	r.Activity.Duration = time.Since(start).Round(time.Millisecond)
	mu.Lock()
	r.Activity.Diff = textutil.Truncate(diff.String(), tools.MaxOutput)
	r.Images = attached
	mu.Unlock()
	switch canon {
	case "task":
		r.Effects = r.Activity.Child.Effects
	case "edit", "write":
		if r.Err == nil {
			r.Effects.Changed = []string{target}
		}
	default:
		r.Effects.Unknown = p.MayWrite
	}
	return
}
