package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"
)

var ErrStreamIdle = errors.New("model stream timed out waiting for data")

// Time only blocked reads. A long generation with regular progress, or
// downstream backpressure from a slow terminal, should not consume the budget.
type idleBody struct {
	io.ReadCloser
	timeout time.Duration
	cancel  context.CancelFunc
}

func (b *idleBody) Read(p []byte) (int, error) {
	timer := time.AfterFunc(b.timeout, b.cancel)
	n, err := b.ReadCloser.Read(p)
	if !timer.Stop() {
		return 0, ErrStreamIdle
	}
	return n, err
}

func (b *idleBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

func doWithIdleTimeout(client *http.Client, req *http.Request, timeout time.Duration) (*http.Response, error) {
	if timeout <= 0 {
		return client.Do(req)
	}
	ctx, cancel := context.WithCancel(req.Context())
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &idleBody{resp.Body, timeout, cancel}
	return resp, nil
}
