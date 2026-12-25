package orchestration

import (
	"crypto/rand"
	"encoding/json"
	"slices"
	"time"

	"github.com/adityaanilraut/theEngine/internal/protect"
)

type Message struct {
	TaskID                   string `json:",omitempty"`
	ID, From, To, Kind, Body string
	Artifacts                []string `json:",omitempty"`
	Sent                     time.Time
	Acknowledged             time.Time `json:",omitzero"`
}

func newMessage(from, to, kind, body string, artifacts []string) Message {
	m := Message{ID: rand.Text(), From: from, To: to, Kind: kind, Body: protect.Redact(body), Sent: time.Now()}
	for _, ref := range artifacts {
		m.Artifacts = append(m.Artifacts, protect.Redact(ref))
	}
	return m
}

func (r *Registry) History(id string) []Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Message
	for _, m := range r.state.Messages {
		if id == "" || m.To == id || m.From == id {
			out = append(out, m)
		}
	}
	return out
}

func (r *Registry) Pending(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.state.Messages, func(m Message) bool { return m.To == id && m.Acknowledged.IsZero() })
}

// Read a bounded batch without consuming it. The caller acknowledges only
// after a successful checkpoint. New arrivals cannot be acknowledged by an
// earlier request, including a request retried after context compaction.
func (r *Registry) Inbox(id string) (string, func() error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make(map[string]bool)
	var batch []Message
	size := 0
	for _, m := range r.state.Messages {
		if m.To != id || !m.Acknowledged.IsZero() {
			continue
		}
		if size+len(m.Body) > 16000 && len(batch) > 0 || len(batch) >= 16 {
			break
		}
		batch = append(batch, m)
		size += len(m.Body)
		ids[m.ID] = true
	}
	if len(batch) == 0 {
		return "", nil
	}
	data, _ := json.Marshal(batch)
	return string(data), func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		next := r.state
		next.Messages = slices.Clone(next.Messages)
		now := time.Now()
		for i, m := range next.Messages {
			if ids[m.ID] {
				next.Messages[i].Acknowledged = now
			}
		}
		// Keep recent history, never trim unread mail.
		if n := len(next.Messages) - 256; n > 0 {
			next.Messages = slices.DeleteFunc(next.Messages, func(m Message) bool {
				if n > 0 && !m.Acknowledged.IsZero() {
					n--
					return true
				}
				return false
			})
		}
		if err := save(r.path, next); err != nil {
			return err
		}
		r.state = next
		return nil
	}
}
