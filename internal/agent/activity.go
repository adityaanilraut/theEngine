package agent

import (
	"sync/atomic"
	"time"
)

type ToolState string

const (
	ToolRunning ToolState = "running"
	ToolDone    ToolState = "done"
	ToolFailed  ToolState = "failed"
	ToolDenied  ToolState = "denied"
	ToolStopped ToolState = "cancelled"
	ToolSaved   ToolState = "saved"
	ToolUnknown ToolState = "unknown"
)

// ToolActivity carries live updates and one final result for an invocation.
// IDs are independent of model-generated call IDs.
type ToolActivity struct {
	ID                           uint64
	Key, RunID, PromptID, CallID string
	Step                         int
	Child                        *TaskResult
	Name                         string
	Target                       string
	State                        ToolState
	Update                       string
	Output                       string
	Diff                         string
	Duration                     time.Duration
}

var toolActivitySequence atomic.Uint64

func NewToolActivity(name, target string) ToolActivity {
	return ToolActivity{ID: toolActivitySequence.Add(1), Name: name, Target: target, State: ToolRunning}
}
