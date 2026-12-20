package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/adityaanilraut/theEngine/internal/protect"
)

var mcpHTTP = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{Transport: tr}
}()

// stderrBuf keeps the last few KB of a stdio server's stderr for diagnostics.
type stderrBuf struct {
	mu sync.Mutex
	b  []byte
}

func (s *stderrBuf) Write(p []byte) (int, error) {
	const maxBytes = 4096
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b = append(s.b, p...)
	if len(s.b) > maxBytes {
		s.b = append([]byte(nil), s.b[len(s.b)-maxBytes:]...)
	}
	return len(p), nil
}

func (s *stderrBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(string(s.b))
}

// start launches a stdio server and reads its messages in the background.
func (c *Client) start() error {
	cmd := exec.Command(c.cfg.Command, c.cfg.Args...)
	setProcessGroup(cmd)
	cmd.Env = (protect.Policy{}).Environment()
	for k, v := range c.cfg.Env {
		cmd.Env = append(cmd.Env, k+"="+os.ExpandEnv(v))
	}
	cmd.Stderr = &c.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	c.cmd, c.stdin = cmd, stdin
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 64<<20)
		for sc.Scan() {
			var m rpcMessage
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				c.dispatch(m)
			}
		}
		c.mu.Lock()
		c.closed = true
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.mu.Unlock()
	}()
	return nil
}

func (c *Client) send(ctx context.Context, m rpcMessage) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if c.cfg.URL == "" {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		_, err = c.stdin.Write(append(data, '\n'))
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.cfg.URL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	c.setHeaders(req)
	resp, err := mcpHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		c.mu.Lock()
		c.session = s
		c.mu.Unlock()
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(b))
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type"))), "text/event-stream") {
		var r rpcMessage
		if json.NewDecoder(resp.Body).Decode(&r) == nil {
			c.dispatch(r)
		}
		return nil
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		var r rpcMessage
		if !ok || json.Unmarshal([]byte(strings.TrimSpace(data)), &r) != nil {
			continue
		}
		c.dispatch(r)
		if r.Method == "" && len(m.ID) > 0 && bytes.Equal(bytes.TrimSpace(r.ID), bytes.TrimSpace(m.ID)) {
			return nil
		}
	}
	return sc.Err()
}

// setHeaders adds the protocol version, configured headers and session id.
func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("MCP-Protocol-Version", protocolVersion)
	for k, v := range c.cfg.Headers {
		req.Header.Set(k, os.ExpandEnv(v))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
	}
}

// endSession asks an HTTP server to release the session, as the spec requests.
func (c *Client) endSession() {
	c.mu.Lock()
	session := c.session
	c.mu.Unlock()
	if session == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.cfg.URL, nil)
	if err != nil {
		return
	}
	c.setHeaders(req)
	if resp, err := mcpHTTP.Do(req); err == nil {
		resp.Body.Close()
	}
}
