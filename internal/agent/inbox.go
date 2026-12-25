package agent

import (
	"context"
	"slices"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/llm"
)

type queuedInput struct{ kind, text string }

// Wake interrupts only speculative inference. The mailbox supplies the data
// on retry, without expanding references or treating it as typed user input.
func (a *Agent) Wake() {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	if a.requestCancel != nil {
		a.requestCancel(errSteered)
	}
}

// QueueInput accepts input only while its originating run is open.
func (a *Agent) QueueInput(ctx context.Context, msg string, followUp bool) bool {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return false
	}
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	if !a.acceptingInput || ctx.Err() != nil {
		return false
	}
	if followUp {
		a.followUps = append(a.followUps, msg)
	} else {
		a.steering = append(a.steering, msg)
		if a.requestCancel != nil {
			a.requestCancel(errSteered)
		}
	}
	a.publishQueue(false)
	return true
}

func (a *Agent) publishQueue(settled bool) {
	if a.OnQueue != nil {
		a.OnQueue(slices.Clone(a.steering), slices.Clone(a.followUps), settled)
	}
}

func (a *Agent) pendingSteering(canContinue bool) bool {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return canContinue && len(a.steering) > 0
}

func (a *Agent) prepareQueued(text string) llm.Message {
	var images []llm.Image
	if a.PrepareQueuedInput != nil {
		text, images = a.PrepareQueuedInput(text)
	}
	return llm.Message{Role: "user", Content: text, Images: images}
}

// nextInput delivers one queued message at a time. At the final boundary,
// checking the queues and stopping input happen under the same lock.
func (a *Agent) nextInput(allowFollowUp bool) (kind, text string) {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	if len(a.steering) > 0 {
		text = a.steering[0]
		a.steering = a.steering[1:]
		a.publishQueue(false)
		return "steer", text
	}
	if allowFollowUp {
		if len(a.followUps) > 0 {
			text = a.followUps[0]
			a.followUps = a.followUps[1:]
			a.publishQueue(false)
			return "follow-up", text
		}
		a.acceptingInput = false
	}
	return "", ""
}
