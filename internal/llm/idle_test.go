package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestIdleStreamCancelsWithoutReplayingText(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := Client{BaseURL: srv.URL, MaxRetries: 2, StreamIdleTimeout: 100 * time.Millisecond}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var text string
	_, _, err := c.ChatStream(ctx, ChatRequest{}, func(s string) { text += s }, nil)
	if !errors.Is(err, ErrStreamIdle) || text != "partial" || requests.Load() != 1 {
		t.Fatalf("text=%q requests=%d err=%v", text, requests.Load(), err)
	}
}

func TestRetryIdleBeforeFirstDelta(t *testing.T) {
	old := retryBase
	retryBase = time.Millisecond
	defer func() { retryBase = old }()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	c := Client{BaseURL: srv.URL, MaxRetries: 1, StreamIdleTimeout: 100 * time.Millisecond}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	msg, _, err := c.ChatStream(ctx, ChatRequest{}, nil, nil)
	if err != nil || msg.Content != "ok" || requests.Load() != 2 {
		t.Fatalf("requests=%d err=%v", requests.Load(), err)
	}
}
