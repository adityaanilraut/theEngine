package llm

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Responses uses flat function definitions and separate items for each call
// and result. Replay the local transcript so switching APIs needs no server state.
func responsesBody(req ChatRequest, includeEncrypted bool) ([]byte, error) {
	input := make([]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch {
		case m.Role == "tool":
			input = append(input, map[string]string{"type": "function_call_output", "call_id": m.ToolCallID, "output": m.Content})
			continue
		case m.Role == "assistant" && m.responseModel == req.Model && len(m.responseItems) > 0:
			for _, item := range m.responseItems {
				input = append(input, item)
			}
			continue
		case len(m.Images) > 0:
			var parts []map[string]string
			if m.Content != "" {
				parts = append(parts, map[string]string{"type": "input_text", "text": m.Content})
			}
			for _, img := range m.Images {
				parts = append(parts, map[string]string{"type": "input_image", "image_url": img.DataURL()})
			}
			input = append(input, map[string]any{"role": m.Role, "content": parts})
		case m.Content != "" || len(m.ToolCalls) == 0:
			input = append(input, map[string]string{"role": m.Role, "content": m.Content})
		}
		for _, call := range m.ToolCalls {
			input = append(input, map[string]string{"type": "function_call", "call_id": call.ID,
				"name": call.Function.Name, "arguments": call.Function.Arguments})
		}
	}
	tools := make([]map[string]any, 0, len(req.Tools))
	for _, t := range req.Tools {
		if t.Type != "function" || t.Function.Name == "" {
			return nil, fmt.Errorf("expected a function tool for /responses")
		}
		flat := map[string]any{"type": "function", "strict": false, "name": t.Function.Name}
		if t.Function.Description != "" {
			flat["description"] = t.Function.Description
		}
		if t.Function.Parameters != nil {
			flat["parameters"] = t.Function.Parameters
		}
		tools = append(tools, flat)
	}
	body := map[string]any{"model": req.Model, "input": input, "tools": tools, "stream": true, "store": false}
	effort := req.ReasoningEffort
	if effort == "" && (req.Model == "gpt-6-luna" || strings.HasPrefix(req.Model, "gpt-6-luna-")) {
		effort = "medium"
	}
	if effort != "" {
		body["reasoning"] = map[string]string{"effort": effort}
		if includeEncrypted && effort != "none" {
			body["include"] = []string{"reasoning.encrypted_content"}
		}
	}
	if req.MaxTokens > 0 {
		body["max_output_tokens"] = req.MaxTokens
	}
	if req.PromptCacheKey != "" {
		body["prompt_cache_key"] = req.PromptCacheKey
	}
	return json.Marshal(body)
}

type responseResult struct {
	Status     string          `json:"status"`
	Error      json.RawMessage `json:"error"`
	Incomplete struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Output []json.RawMessage `json:"output"`
	Usage  struct {
		Cost          *float64                 `json:"cost"`
		Input         int                      `json:"input_tokens"`
		Output        int                      `json:"output_tokens"`
		Details       *PromptTokensDetails     `json:"input_tokens_details"`
		OutputDetails *CompletionTokensDetails `json:"output_tokens_details"`
	} `json:"usage"`
}

// The terminal event contains the complete output, including parallel calls.
// Stream text and signal tool start early, but never execute argument fragments.
func readResponse(r io.Reader, isJSON bool, onText func(string), start func()) (Message, Usage, error) {
	if isJSON {
		var result responseResult
		if err := json.NewDecoder(r).Decode(&result); err != nil {
			return Message{}, Usage{}, err
		}
		return result.finish(onText, start)
	}
	var streamed bool
	var outMsg Message
	var outUsage Usage
	var completed bool
	_, err := scanSSE(r, func(data string) (bool, error) {
		var event struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
			Item  struct {
				Type string `json:"type"`
			} `json:"item"`
			Response responseResult `json:"response"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return false, fmt.Errorf("invalid response event: %w", err)
		}
		switch event.Type {
		case "response.output_text.delta", "response.refusal.delta":
			if onText != nil && event.Delta != "" {
				onText(event.Delta)
				streamed = true
			}
		case "response.output_item.added":
			if event.Item.Type == "function_call" && start != nil {
				start()
				start = nil
			}
		case "response.completed", "response.incomplete", "response.failed":
			if streamed {
				onText = nil
			}
			var ferr error
			outMsg, outUsage, ferr = event.Response.finish(onText, start)
			completed = true
			return true, ferr
		case "error":
			return false, fmt.Errorf("API stream error: %s", data)
		}
		return false, nil
	})
	if err != nil {
		return Message{}, Usage{}, err
	}
	if completed {
		return outMsg, outUsage, nil
	}
	return Message{}, Usage{}, io.ErrUnexpectedEOF
}

func (r responseResult) finish(onText func(string), start func()) (Message, Usage, error) {
	msg := Message{Role: "assistant", FinishReason: "stop"}
	usage := Usage{
		Cost:                    r.Usage.Cost,
		PromptTokens:            r.Usage.Input,
		CompletionTokens:        r.Usage.Output,
		PromptTokensDetails:     r.Usage.Details,
		CompletionTokensDetails: r.Usage.OutputDetails,
	}
	if hasJSONError(r.Error) {
		return Message{}, usage, fmt.Errorf("API error: %s", r.Error)
	}
	switch r.Status {
	case "completed":
	case "incomplete":
		if r.Incomplete.Reason != "max_output_tokens" {
			return Message{}, usage, fmt.Errorf("incomplete response: %s", r.Incomplete.Reason)
		}
		msg.FinishReason = "length"
	default:
		return Message{}, usage, fmt.Errorf("unexpected response status %q", r.Status)
	}
	for _, raw := range r.Output {
		var item struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
			FunctionCall
			Content []struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Refusal string `json:"refusal"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return Message{}, usage, err
		}
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				switch part.Type {
				case "output_text":
					msg.Content += part.Text
				case "refusal":
					msg.Content += part.Refusal
				}
			}
		case "function_call":
			if msg.FinishReason == "length" {
				continue
			}
			if item.CallID == "" {
				return Message{}, usage, fmt.Errorf("function call missing call_id")
			}
			msg.FinishReason = "tool_calls"
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{ID: item.CallID, Type: "function", Function: item.FunctionCall})
		}
	}
	if err := finishMessage(&msg); err != nil {
		return Message{}, usage, err
	}
	if len(msg.ToolCalls) > 0 {
		msg.responseItems = r.Output
	} else if msg.Content == "" && msg.FinishReason != "length" {
		return Message{}, usage, io.ErrUnexpectedEOF
	}
	emitComplete(&msg, onText, nil, start)
	return msg, usage, nil
}
