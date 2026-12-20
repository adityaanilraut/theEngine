// Package lsp issues a single bounded query against a local stdio server.
// A fresh server sees the current worktree without a file watcher or stale overlays.
package lsp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/textproto"
	"strconv"
)

type object = map[string]any
type client struct {
	in          *bufio.Reader
	out         io.Writer
	uri         string
	diagnostics json.RawMessage
}

func (c *client) send(msg object) error {
	msg["jsonrpc"] = "2.0"
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(c.out, "Content-Length: %d\r\n\r\n", len(data)); err != nil {
		return err
	}
	_, err = c.out.Write(data)
	return err
}

func (c *client) wait(id string) (json.RawMessage, error) {
	for {
		if id == "" && c.diagnostics != nil {
			return c.diagnostics, nil
		}
		headers, err := textproto.NewReader(c.in).ReadMIMEHeader()
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(headers.Get("Content-Length"))
		if err != nil || size < 1 || size > 16<<20 {
			return nil, fmt.Errorf("invalid LSP frame size")
		}
		data := make([]byte, size)
		if _, err = io.ReadFull(c.in, data); err != nil {
			return nil, err
		}
		var msg struct {
			ID, Result, Error json.RawMessage
			Method            string
			Params            struct {
				URI         string
				Diagnostics json.RawMessage
				Items       []json.RawMessage
			}
		}
		if err = json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		switch {
		case msg.Method == "textDocument/publishDiagnostics" && msg.Params.URI == c.uri:
			c.diagnostics = msg.Params.Diagnostics
		case msg.Method != "" && msg.ID != nil:
			reply := object{"id": msg.ID, "result": nil}
			if msg.Method == "workspace/configuration" {
				reply["result"] = make([]any, len(msg.Params.Items))
			}
			if msg.Method == "workspace/applyEdit" {
				reply["result"] = object{"applied": false}
			}
			if err = c.send(reply); err != nil {
				return nil, err
			}
		case msg.Method == "" && string(msg.ID) == id:
			if msg.Error != nil {
				return nil, fmt.Errorf("language server: %s", msg.Error)
			}
			return msg.Result, nil
		}
	}
}

func (c *client) query(root, lang, text string, q Query) (json.RawMessage, error) {
	params := object{"processId": nil, "rootUri": root, "capabilities": object{"textDocument": object{"publishDiagnostics": object{}}, "workspace": object{"configuration": true}}}
	if err := c.send(object{"id": 1, "method": "initialize", "params": params}); err != nil {
		return nil, err
	}
	if _, err := c.wait("1"); err != nil {
		return nil, err
	}
	if err := c.send(object{"method": "initialized", "params": object{}}); err != nil {
		return nil, err
	}
	doc := object{"uri": c.uri, "version": 1, "languageId": lang, "text": text}
	if err := c.send(object{"method": "textDocument/didOpen", "params": object{"textDocument": doc}}); err != nil {
		return nil, err
	}
	if q.Action == "diagnostics" {
		return c.wait("")
	}
	params = object{"textDocument": object{"uri": c.uri}, "position": object{"line": q.Line - 1, "character": q.Column - 1}}
	method := "textDocument/" + q.Action
	switch q.Action {
	case "references":
		params["context"] = object{"includeDeclaration": true}
	case "rename":
		params["newName"] = q.NewName
	case "symbols":
		method = "workspace/symbol"
		params = object{"query": q.Query}
	}
	if err := c.send(object{"id": 2, "method": method, "params": params}); err != nil {
		return nil, err
	}
	return c.wait("2")
}
