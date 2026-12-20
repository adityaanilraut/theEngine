package llm

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    *int         `json:"index"`
				ID       string       `json:"id"`
				Function FunctionCall `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage          `json:"usage"`
	Error json.RawMessage `json:"error"`
}

func readJSONResponse(r io.Reader, onText, onReasoning func(string), start func()) (Message, Usage, error) {
	var resp struct {
		Choices []struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		} `json:"choices"`
		Usage *Usage          `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.NewDecoder(r).Decode(&resp); err != nil {
		return Message{}, Usage{}, err
	}
	if hasJSONError(resp.Error) {
		return Message{}, Usage{}, fmt.Errorf("API error: %s", resp.Error)
	}
	if len(resp.Choices) == 0 {
		return Message{}, Usage{}, io.ErrUnexpectedEOF
	}
	msg := resp.Choices[0].Message
	msg.Role = "assistant"
	msg.FinishReason = resp.Choices[0].FinishReason
	if err := finishMessage(&msg); err != nil {
		return Message{}, Usage{}, err
	}
	emitComplete(&msg, onText, onReasoning, start)
	var usage Usage
	if resp.Usage != nil {
		usage = *resp.Usage
	}
	return msg, usage, nil
}

func hasJSONError(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

func emitComplete(msg *Message, onText, onReasoning func(string), start func()) {
	if len(msg.ToolCalls) > 0 && start != nil {
		start()
	}
	if msg.ReasoningContent != "" && onReasoning != nil {
		onReasoning(msg.ReasoningContent)
	}
	if msg.Content != "" && onText != nil {
		onText(msg.Content)
	}
}

// scanSSE calls handle for each non-empty SSE data payload until [DONE] or stop.
// It returns done=true if a [DONE] sentinel or early stop (handle returning done=true) occurred.
func scanSSE(r io.Reader, handle func(data string) (stop bool, err error)) (bool, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			return true, nil
		}
		stop, err := handle(data)
		if err != nil {
			return false, err
		}
		if stop {
			return true, nil
		}
	}
	return false, sc.Err()
}

func readStreamProgress(r io.Reader, onText, onReasoning func(string), start func()) (Message, Usage, error) {
	msg := Message{Role: "assistant"}
	var usage Usage
	var text, reasoning strings.Builder
	// indexMap tracks provider tool-call index -> slot in msg.ToolCalls so that
	// sparse/large indices don't over-allocate and reused indices with a new ID
	// route subsequent argument deltas to the new slot.
	indexMap := map[int]int{}
	done, err := scanSSE(r, func(data string) (bool, error) {
		var ch streamChunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			return false, fmt.Errorf("invalid completion stream event: %w", err)
		}
		if hasJSONError(ch.Error) {
			return false, fmt.Errorf("API stream error: %s", ch.Error)
		}
		if ch.Usage != nil {
			usage = *ch.Usage
		}
		for _, choice := range ch.Choices {
			if len(choice.Delta.ToolCalls) > 0 && start != nil {
				start()
				start = nil
			}
			if choice.FinishReason != "" {
				msg.FinishReason = choice.FinishReason
			}
			if d := choice.Delta.ReasoningContent; d != "" {
				reasoning.WriteString(d)
				if onReasoning != nil {
					onReasoning(d)
				}
			}
			if d := choice.Delta.Content; d != "" {
				text.WriteString(d)
				if onText != nil {
					onText(d)
				}
			}
			for _, tc := range choice.Delta.ToolCalls {
				var slot int
				if tc.Index != nil {
					idx := *tc.Index
					existing, ok := indexMap[idx]
					// Some providers reuse an index for distinct calls; a new id means a new call.
					if !ok || (tc.ID != "" && msg.ToolCalls[existing].ID != "" && msg.ToolCalls[existing].ID != tc.ID) {
						slot = len(msg.ToolCalls)
						msg.ToolCalls = append(msg.ToolCalls, ToolCall{Type: "function"})
						indexMap[idx] = slot
					} else {
						slot = existing
					}
				} else {
					if len(msg.ToolCalls) == 0 || (tc.ID != "" && msg.ToolCalls[len(msg.ToolCalls)-1].ID != "" && msg.ToolCalls[len(msg.ToolCalls)-1].ID != tc.ID) {
						msg.ToolCalls = append(msg.ToolCalls, ToolCall{Type: "function"})
					}
					slot = len(msg.ToolCalls) - 1
				}
				call := &msg.ToolCalls[slot]
				if tc.ID != "" {
					call.ID = tc.ID
				}
				call.Function.Name += tc.Function.Name
				call.Function.Arguments += tc.Function.Arguments
			}
		}
		return false, nil
	})
	if err != nil {
		return msg, usage, err
	}
	if msg.FinishReason == "" && (!done || text.Len() == 0 && reasoning.Len() == 0 && len(msg.ToolCalls) == 0) {
		return msg, usage, io.ErrUnexpectedEOF
	}
	msg.Content = text.String()
	msg.ReasoningContent = reasoning.String()
	return msg, usage, finishMessage(&msg)
}

func finishMessage(msg *Message) error {
	if msg.FinishReason == "content_filter" {
		return fmt.Errorf("completion stopped by provider content filter")
	}
	in := msg.ToolCalls
	seen := make(map[string]bool, len(in))
	for _, tc := range in {
		if tc.ID == "" {
			continue
		}
		if seen[tc.ID] {
			return fmt.Errorf("duplicate tool call ID %q", tc.ID)
		}
		seen[tc.ID] = true
	}
	calls := in[:0]
	for i, tc := range in {
		if tc.Function.Name == "" {
			if msg.FinishReason != "length" {
				return fmt.Errorf("incomplete tool call at index %d: missing function name", i)
			}
			continue
		}
		if tc.Type == "" {
			tc.Type = "function"
		}
		if tc.ID == "" {
			tc.ID = fmt.Sprintf("call_%d", i)
			for seen[tc.ID] {
				tc.ID += "_"
			}
			seen[tc.ID] = true
		}
		calls = append(calls, tc)
	}
	msg.ToolCalls = calls
	return nil
}
