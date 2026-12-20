package ui

import (
	"context"
	"errors"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/permissions"
)

func TestAskGuardsAndCancel(t *testing.T) {
	u := &UI{}
	if _, err := u.Ask(context.Background(), permissions.Request{Tool: "test", Arguments: []byte(`{}`)}); err == nil {
		t.Error("Ask before StartInput should fail")
	}
	u.lines = make(chan string)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := u.Ask(ctx, permissions.Request{Tool: "test", Arguments: []byte(`{}`)}); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

func TestAskDrainsStaleInput(t *testing.T) {
	u := &UI{lines: make(chan string, 1)}
	u.lines <- "stale"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := u.Ask(ctx, permissions.Request{Tool: "test", Arguments: []byte(`{}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected stale line drained and ctx canceled, got %v", err)
	}
	if len(u.lines) != 0 {
		t.Errorf("stale line was not drained")
	}
}

func TestBusyHandlerRoutingAndAskPause(t *testing.T) {
	u := &UI{lines: make(chan string, 4)}
	var got string
	stop := u.SetBusyHandler(func(s string) { got = s })
	u.modeMu.Lock()
	if u.busyHandler == nil || u.approval != nil {
		u.modeMu.Unlock()
		t.Fatal("expected busy handler active and not asking")
	}
	u.modeMu.Unlock()
	u.submit("steer me")
	if got != "steer me" {
		t.Errorf("busyHandler got %q, want %q", got, "steer me")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = u.Ask(ctx, permissions.Request{Tool: "test", Arguments: []byte(`{}`)})
	u.modeMu.Lock()
	if u.approval != nil {
		u.modeMu.Unlock()
		t.Error("asking flag should reset after Ask returns")
	} else {
		u.modeMu.Unlock()
	}
	stop()
	u.modeMu.Lock()
	if u.busyHandler != nil {
		u.modeMu.Unlock()
		t.Error("busyHandler should be cleared after stop()")
	} else {
		u.modeMu.Unlock()
	}
}

func TestReasoningMidReasonTransitions(t *testing.T) {
	u := &UI{}
	u.Reasoning("")
	if u.midReason {
		t.Error("empty Reasoning should not set midReason")
	}
	u.Reasoning("thinking")
	if !u.midReason {
		t.Error("expected midReason=true after partial reasoning chunk")
	}
	u.EndTurn()
	if u.midReason {
		t.Error("expected midReason=false after EndTurn")
	}
	u.Reasoning("line\n")
	if u.midReason {
		t.Error("expected midReason=false after newline-terminated reasoning")
	}
}
