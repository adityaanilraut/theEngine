package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client talks to OpenAI-compatible Chat Completions and Responses endpoints.
type Client struct {
	BaseURL    string
	APIKey     string
	MaxRetries int
	HTTP       *http.Client

	mu                 sync.Mutex
	toolCompat         map[string]toolReasoning
	noStreamOpts       bool // server rejects stream_options
	noPromptCacheKey   bool // server rejects prompt_cache_key
	noEncryptedInclude bool // server rejects include=["reasoning.encrypted_content"]
}

type retryCallbackKey struct{}
type toolStartKey struct{}

// WithToolStart marks the boundary after which steering must wait for this batch.
func WithToolStart(ctx context.Context, start func()) context.Context {
	return context.WithValue(ctx, toolStartKey{}, start)
}

// IsContextOverflow recognizes a rejected input, never a transient transport error.
func IsContextOverflow(err error) bool {
	e, ok := errors.AsType[*apiError](err)
	if !ok || (e.status != 400 && e.status != 413 && e.status != 422) {
		return false
	}
	body := strings.ToLower(e.body)
	for _, marker := range []string{"context_length_exceeded", "maximum context length", "context window exceeded", "context_length_error", "input is too long", "prompt is too long", "context_overflow"} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

// WithRetryCallback reports backoff for this request without observing other
// requests made by the same client.
func WithRetryCallback(ctx context.Context, fn func(int, time.Duration, error)) context.Context {
	return context.WithValue(ctx, retryCallbackKey{}, fn)
}

// DefaultHTTPClient returns an HTTP client suited for streaming completions:
// no overall timeout (streams can be long), but a response-header timeout so
// hung servers fail and retry instead of blocking forever.
func DefaultHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 2 * time.Minute
	return &http.Client{Transport: tr, CheckRedirect: checkModelRedirect}
}

// A 307 or 308 can forward the entire conversation, even without an API key.
// Bind redirects to the original scheme, host and port and retain Go's hop cap.
func checkModelRedirect(req *http.Request, via []*http.Request) error {
	origin := via[0].URL
	if len(via) >= 10 || req.URL.Scheme != origin.Scheme || !strings.EqualFold(req.URL.Host, origin.Host) {
		return http.ErrUseLastResponse
	}
	return nil
}

var defaultHTTP = DefaultHTTPClient()

type apiError struct {
	status     int
	body       string
	retryAfter time.Duration
}

func (e *apiError) Error() string { return fmt.Sprintf("API error %d: %s", e.status, e.body) }

// ErrorSummary is the short message for an interactive model request failure.
// The original error retains the response body for diagnostic logs.
func ErrorSummary(err error) (string, bool) {
	if IsContextOverflow(err) {
		return "Context too large. Reduce attachments or start a shorter prompt with /new.", true
	}
	if request, ok := errors.AsType[*url.Error](err); ok {
		if request.Timeout() {
			return "Model endpoint timed out. Check connectivity and retry.", true
		}
		if _, ok := errors.AsType[*net.DNSError](err); ok {
			return "Cannot resolve the model host. Check the endpoint URL and DNS.", true
		}
		if _, ok := errors.AsType[*net.OpError](err); ok {
			return "Cannot connect to the model endpoint. Check the URL, network and provider availability.", true
		}
	}
	e, ok := errors.AsType[*apiError](err)
	if !ok {
		return "", false
	}
	switch e.status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return fmt.Sprintf("Model rejected the request (HTTP %d). Check model settings and supported options. Use -log for details.", e.status), true
	case http.StatusUnauthorized:
		return "Authentication failed (HTTP 401). Check the API key for your model endpoint.", true
	case http.StatusForbidden:
		return "Access denied (HTTP 403). Check access to the selected model.", true
	case http.StatusNotFound:
		return "Model request returned HTTP 404. Check the endpoint URL and model name.", true
	case http.StatusTooManyRequests:
		return "The model endpoint is still rate limiting requests (HTTP 429).", true
	default:
		return fmt.Sprintf("Model request returned HTTP %d. Use -log for provider details.", e.status), true
	}
}

var retryBase = time.Second

// ChatStream streams one completion, calling onText for text deltas and
// onReasoning for reasoning_content deltas. Transient failures are retried
// as long as no output has been streamed yet.
func (c *Client) ChatStream(ctx context.Context, chat ChatRequest, onText, onReasoning func(string)) (Message, Usage, error) {
	req := modelRequest{ChatRequest: chat, path: "/chat/completions"}
	req.Stream = true
	c.applyCompat(&req)
	body, err := req.body()
	if err != nil {
		return Message{}, Usage{}, err
	}
	emitted := false
	wrap := func(fn func(string)) func(string) {
		return func(s string) {
			emitted = true
			if fn != nil {
				fn(s)
			}
		}
	}
	emit, emitReasoning := wrap(onText), wrap(onReasoning)
	for attempt := 0; ; attempt++ {
		msg, usage, err := c.try(ctx, req.path, body, emit, emitReasoning)
		if err == nil {
			if len(msg.responseItems) > 0 {
				msg.responseModel = req.Model
			}
			return msg, usage, nil
		}
		if ctx.Err() != nil {
			return Message{}, Usage{}, ctx.Err()
		}
		delay := retryBase << min(attempt, 6)
		if ae, ok := errors.AsType[*apiError](err); ok {
			if IsContextOverflow(err) {
				return Message{}, Usage{}, err
			}
			if ae.status == http.StatusBadRequest && c.downgradeCompat(&req, ae.body) {
				body, err = req.body()
				if err != nil {
					return Message{}, Usage{}, err
				}
				attempt--
				continue
			}
			if ae.status != 429 && ae.status != 408 && ae.status < 500 {
				return Message{}, Usage{}, err
			}
			delay = max(delay, ae.retryAfter)
		}
		if emitted || attempt >= c.MaxRetries {
			return Message{}, Usage{}, err
		}
		delay = min(delay, time.Minute)
		if jitter := delay / 4; jitter > 0 {
			delay += time.Duration(rand.Int64N(int64(jitter)))
		}
		if fn, ok := ctx.Value(retryCallbackKey{}).(func(int, time.Duration, error)); ok && fn != nil {
			fn(attempt+1, delay, err)
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return Message{}, Usage{}, ctx.Err()
		}
	}
}

type modelRequest struct {
	ChatRequest
	path             string
	includeEncrypted bool
}

// A Chat Completions provider may advertise one or both alternatives.
// Only use "none" for an unspecified effort, never override an explicit level.
type toolReasoning struct {
	allowNone    bool
	useResponses bool
}

func (req *modelRequest) routeTools(compat toolReasoning) bool {
	switch {
	case req.ReasoningEffort == "" && compat.allowNone:
		req.ReasoningEffort = "none"
	case compat.useResponses:
		req.path = "/responses"
	default:
		return false
	}
	return true
}

func (req modelRequest) body() ([]byte, error) {
	if req.path == "/responses" {
		return responsesBody(req.ChatRequest, req.includeEncrypted)
	}
	return json.Marshal(req.ChatRequest)
}

func (c *Client) applyCompat(req *modelRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	req.includeEncrypted = !c.noEncryptedInclude
	if c.noPromptCacheKey {
		req.PromptCacheKey = ""
	}
	if len(req.Tools) > 0 && req.ReasoningEffort != "none" {
		// Luna defaults to reasoning. Other providers may support the same
		// model through Chat Completions, so let them advertise the restriction.
		luna := req.Model == "gpt-6-luna" || strings.HasPrefix(req.Model, "gpt-6-luna-")
		openAI := strings.TrimRight(c.BaseURL, "/") == "https://api.openai.com/v1"
		compat := c.toolCompat[req.Model]
		if openAI && luna {
			compat.useResponses = true
		}
		req.routeTools(compat)
	}
	if req.path == "/chat/completions" && !c.noStreamOpts {
		req.StreamOptions = &StreamOptions{IncludeUsage: true}
	}
}

func (c *Client) downgradeCompat(req *modelRequest, body string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	body = strings.ToLower(body)
	switch {
	case req.path == "/chat/completions" && req.StreamOptions != nil && strings.Contains(body, "stream_options"):
		c.noStreamOpts = true
		req.StreamOptions = nil
		return true
	case req.PromptCacheKey != "" && strings.Contains(body, "prompt_cache_key"):
		c.noPromptCacheKey = true
		req.PromptCacheKey = ""
		return true
	case req.path == "/responses" && req.includeEncrypted && strings.Contains(body, "include"):
		c.noEncryptedInclude = true
		req.includeEncrypted = false
		return true
	case req.path == "/chat/completions" && len(req.Tools) > 0 && req.ReasoningEffort != "none" && strings.Contains(body, "reasoning_effort"):
		compat := toolReasoning{
			allowNone:    strings.Contains(body, "none"),
			useResponses: strings.Contains(body, "tool") && strings.Contains(body, "/responses"),
		}
		if !req.routeTools(compat) {
			return false
		}
		if c.toolCompat == nil {
			c.toolCompat = make(map[string]toolReasoning)
		}
		c.toolCompat[req.Model] = compat
		return true
	}
	return false
}

// do returns an open response on success. The caller closes its body.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	hc := c.HTTP
	if hc == nil {
		hc = defaultHTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &apiError{
			status:     resp.StatusCode,
			body:       strings.TrimSpace(string(b)),
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}
	return resp, nil
}

func (c *Client) try(ctx context.Context, path string, body []byte, onText, onReasoning func(string)) (Message, Usage, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.BaseURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return Message{}, Usage{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.do(req)
	if err != nil {
		return Message{}, Usage{}, err
	}
	defer resp.Body.Close()
	start, _ := ctx.Value(toolStartKey{}).(func())
	isJSON := strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type"))), "application/json")
	if path == "/responses" {
		return readResponse(resp.Body, isJSON, onText, start)
	}
	if isJSON {
		return readJSONResponse(resp.Body, onText, onReasoning, start)
	}
	return readStreamProgress(resp.Body, onText, onReasoning, start)
}

// ListModels queries the OpenAI-compatible GET /models endpoint and returns
// sorted, unique model IDs.
func (c *Client) ListModels(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(c.BaseURL, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(payload.Data))
	for _, m := range payload.Data {
		if id := strings.TrimSpace(m.ID); id != "" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// parseRetryAfter accepts both forms of the header: seconds or an HTTP date.
func parseRetryAfter(h string) time.Duration {
	h = strings.TrimSpace(h)
	if s, err := strconv.Atoi(h); err == nil {
		return max(time.Duration(s)*time.Second, 0)
	}
	if t, err := http.ParseTime(h); err == nil {
		return max(time.Until(t), 0)
	}
	return 0
}
