// Package mcp is a Model Context Protocol client that exposes server tools
// as tools.Tool values.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adityaanilraut/theEngine/internal/tools"
)

const protocolVersion = "2025-06-18"

// Server configures an MCP server: either a local command speaking JSON-RPC
// over stdio, or a streamable HTTP endpoint.
type Server struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

type Client struct {
	name   string
	cfg    Server
	nextID atomic.Int64

	mu      sync.Mutex
	pending map[int64]chan rpcMessage
	closed  bool
	session string // HTTP session id

	cmd       *exec.Cmd // stdio transport
	stdin     io.WriteCloser
	stderr    stderrBuf
	writeMu   sync.Mutex
	closeOnce sync.Once
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Connect starts or connects to a server, performs the handshake and returns
// its tools. clientVersion is reported to the server in clientInfo.
func Connect(ctx context.Context, name string, cfg Server, clientVersion string) (*Client, []*tools.Tool, error) {
	if cfg.URL == "" && cfg.Command == "" {
		return nil, nil, fmt.Errorf("mcp %s: command or url is required", name)
	}
	c := &Client{name: name, cfg: cfg, pending: map[int64]chan rpcMessage{}}
	if cfg.URL == "" {
		if err := c.start(); err != nil {
			return nil, nil, err
		}
	}
	_, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "theEngine", "version": clientVersion},
	})
	if err == nil {
		err = c.send(ctx, rpcMessage{JSONRPC: "2.0", Method: "notifications/initialized"})
	}
	var ts []*tools.Tool
	if err == nil {
		ts, err = c.listTools(ctx)
	}
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	return c, ts, nil
}

// dispatch routes a response to its waiting caller and answers server requests.
func (c *Client) dispatch(m rpcMessage) {
	if m.Method != "" {
		if len(m.ID) > 0 {
			reply := rpcMessage{JSONRPC: "2.0", ID: m.ID}
			if m.Method == "ping" {
				reply.Result = json.RawMessage("{}")
			} else {
				reply.Error = &rpcError{-32601, "method not supported"}
			}
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = c.send(ctx, reply)
			}()
		}
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(string(m.ID)), 10, 64)
	if err != nil {
		return
	}
	c.mu.Lock()
	ch := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ch != nil {
		ch <- m
	}
}

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan rpcMessage, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("mcp %s: server is not running", c.name)
	}
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	msg := rpcMessage{JSONRPC: "2.0", ID: json.RawMessage(strconv.FormatInt(id, 10)), Method: method, Params: params}
	if err := c.send(ctx, msg); err != nil {
		return nil, fmt.Errorf("mcp %s: %w", c.name, err)
	}
	var m rpcMessage
	var ok bool
	if c.cfg.URL != "" { // HTTP responses are dispatched before send returns
		select {
		case m, ok = <-ch:
		default:
			return nil, fmt.Errorf("mcp %s: no response to %s", c.name, method)
		}
	} else {
		select {
		case m, ok = <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if !ok {
		if detail := c.stderr.String(); detail != "" {
			return nil, fmt.Errorf("mcp %s: server exited: %s", c.name, detail)
		}
		return nil, fmt.Errorf("mcp %s: server exited", c.name)
	}
	if m.Error != nil {
		return nil, fmt.Errorf("mcp %s: %s", c.name, m.Error.Message)
	}
	return m.Result, nil
}

// Close stops a stdio server or ends an HTTP session.
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		if c.cfg.URL != "" {
			c.endSession()
			return
		}
		if c.cmd == nil {
			return
		}
		c.stdin.Close()
		done := make(chan struct{})
		go func() { c.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			killProcessGroup(c.cmd)
			select {
			case <-done:
			case <-time.After(time.Second):
			}
		}
	})
}
