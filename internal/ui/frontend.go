package ui

import (
	"context"
	"strings"
	"time"

	"github.com/adityaanilraut/theEngine/internal/agent"
	"github.com/adityaanilraut/theEngine/internal/llm"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/session"
)

// Frontend is what the app needs from a user interface. *UI (plain line
// mode) and the Bubble Tea adapter in internal/tui both implement it.
type Frontend interface {
	Text(s string)      // streamed assistant text
	Reasoning(s string) // streamed reasoning deltas
	Log(s string)       // tool activity and status lines
	Error(s string)
	EndTurn()

	StartInput()
	Input(prompt string) (string, bool)
	Ask(ctx context.Context, request permissions.Request) (string, error)
	// SetBusyHandler routes submissions to the active run. The returned
	// function restores idle input handling for future submissions.
	SetBusyHandler(fn func(string)) func()
	// UpdateQueue shows pending messages. On settlement it returns any messages
	// still pending to the user, in the order the agent would have used them.
	UpdateQueue(steering, followUps []string, settled bool)
	RestoreInput(lines []string)

	// Status updates persistent status text (model, tokens, permission
	// mode). Frontends without a status line ignore it.
	Status(Status)
}

// Status holds structured fields for a frontend's status bar.
type Status struct {
	Plan        bool
	Permission  string
	Model       string
	GitBranch   string
	GitDirty    bool
	Tokens      int
	ContextSize int
	InputBudget int
	PromptTok   int
	CompTok     int
	CachedTok   int
	Cost        float64
	HasCost     bool
	Thinking    string
}

// TimedInput is optionally implemented by frontends that can wake up an idle
// prompt when a scheduled job becomes due.
type TimedInput interface {
	InputUntil(string, time.Time) (line string, ok, expired bool)
}

// Workspace is the interactive terminal's structured display. Plain and
// headless frontends continue to consume the stream and diagnostic logs.
type Workspace interface {
	Progress(label string, retryUntil time.Time)
	ToolActivity(agent.ToolActivity)
	QueuedMessage(kind, text string)
	Replay([]llm.Message, []agent.ToolActivity)
	PickSession([]*session.Session, string) (id string, selected bool)
	InspectTools()
}

// Choice is one item shown in an interactive selection picker.
type Choice struct {
	ID     string
	Title  string
	Detail string
}

// ChoicePicker is optionally implemented by frontends that support interactive
// selection lists (such as /model and /thinking pickers).
type ChoicePicker interface {
	PickChoice(title string, items []Choice) (id string, selected bool)
}

type Command struct {
	Name        string
	Arguments   string
	Description string
}

var _ Frontend = (*UI)(nil)

// IsDiffLog reports whether a log message contains diff lines worth colouring.
func IsDiffLog(s string) bool {
	return strings.Contains(s, "│ + ") || strings.Contains(s, "│ - ") ||
		strings.HasPrefix(s, "  + ") || strings.HasPrefix(s, "  - ")
}

// DiffColor returns the ANSI SGR code for one diff log line: green for
// additions, red for removals, and fallback otherwise.
func DiffColor(line, fallback string) string {
	switch {
	case strings.HasPrefix(line, "  │ + "), strings.HasPrefix(line, "  + "):
		return "32"
	case strings.HasPrefix(line, "  │ - "), strings.HasPrefix(line, "  - "):
		return "31"
	}
	return fallback
}

// AgentMonitor receives one stream per invocation, including resumed agents.
// The run pointer identifies an invocation, even without a saved session ID.
type AgentMonitor interface {
	AgentActivity(*AgentRun, agent.Event, agent.UsageStats)
	AgentMode(reset, canStop bool)
}

type AgentRun struct {
	Parent                                  string
	Depth                                   int
	ID, Profile, Description, Model, Prompt string
	Background                              bool
	Cancel                                  context.CancelFunc
}
