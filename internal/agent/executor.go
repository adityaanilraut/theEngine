package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/textutil"
	"github.com/adityaanilraut/theEngine/internal/tools"
)

// A child reports observed effects even if a later step failed.
type Effects struct {
	Changed []string
	Unknown bool
}

type TaskResult struct {
	RunID   string
	Outcome Outcome
	Usage   UsageStats
	Effects Effects
}

type taskKey struct{}

func (a *Agent) ReportTask(ctx context.Context, err error) TaskResult {
	result := TaskResult{a.runID, outcomeFor(err), a.stats, a.effects}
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
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	execute := func(i int) {
		results[i] = a.execute(ctx, batch[i])
		if results[i].journalErr != nil {
			cancel()
		}
	}
	for i := 0; i < len(batch); {
		if !concurrent(i) {
			execute(i)
			i++
			continue
		}
		j := i + 1
		for j < len(batch) && concurrent(j) {
			j++
		}
		var wg sync.WaitGroup
		for k := i; k < min(j, i+parallelism); k++ {
			wg.Go(func() {
				for n := k; n < j; n += parallelism {
					execute(n)
				}
			})
		}
		wg.Wait()
		i = j
	}
	messages := make([]llm.Message, len(results))
	var images []tools.ImageAttachment
	var journalErr error
	for i, r := range results {
		e := r.Activity
		messages[i] = llm.Message{Role: "tool", ToolCallID: e.CallID, Content: e.Output}
		images = append(images, r.Images...)
		if r.journalErr != nil {
			journalErr = errors.Join(journalErr, r.journalErr)
		}
		backgroundBash := false
		if e.Name == "bash" && batch[i].prepared != nil {
			var in struct{ Background bool }
			backgroundBash = json.Unmarshal(batch[i].prepared.Args, &in) == nil && in.Background
		}
		if r.Effects.Unknown || len(r.Effects.Changed) > 0 {
			a.Verification = Unchecked
		}
		tracker.record(r, backgroundBash)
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
		target = p.Target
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
			log("  ✗ " + label + ": " + textutil.OneLine(r.Err.Error(), 120))
			e.Output = strings.TrimSpace(e.Output + "\nerror: " + r.Err.Error())
		} else if a.Verbose {
			log(fmt.Sprintf("  ✓ %s (%s, %dB)", label, e.Duration, len(e.Output)))
		}
		e.Output = textutil.Truncate(e.Output, tools.MaxOutput)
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
