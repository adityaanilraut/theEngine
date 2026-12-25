// Package llm is a streaming client for OpenAI-compatible model APIs.
package llm

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Image is an inline image attached to a message.
// Data holds base64-encoded image bytes (or a URL) and MIMEType is e.g. "image/png".
type Image struct {
	MIMEType string `json:"mime_type"`
	Data     string `json:"data"`
}

// DataURL returns the data URL (or raw URL) suitable for OpenAI image_url parts.
func (img Image) DataURL() string {
	if strings.HasPrefix(img.Data, "data:") || strings.HasPrefix(img.Data, "http://") || strings.HasPrefix(img.Data, "https://") {
		return img.Data
	}
	return "data:" + img.MIMEType + ";base64," + img.Data
}

func parseImageURL(u string) Image {
	if rest, ok := strings.CutPrefix(u, "data:"); ok {
		if meta, data, ok := strings.Cut(rest, ","); ok {
			mimeType := strings.TrimSuffix(meta, ";base64")
			return Image{MIMEType: mimeType, Data: data}
		}
	}
	return Image{Data: u}
}

// Message is a chat message in the OpenAI chat completions format.
// JSON encoding and decoding use MarshalJSON and UnmarshalJSON.
type Message struct {
	Role             string
	Content          string
	Images           []Image
	ReasoningContent string
	ToolCalls        []ToolCall
	ToolCallID       string
	FinishReason     string

	// In-memory context for this input. The agent renders it only on a
	// request copy, keeping user text and saved conversations unchanged.
	ProjectHint string `json:"-"`

	// Preserve ordered Responses items (including encrypted reasoning) for
	// in-memory tool continuations only. Keep sessions and Chat JSON portable.
	responseModel string
	responseItems []json.RawMessage
}

// ClearResponseItems prevents replay of provider-specific encrypted state
// when switching accounts, including accounts sharing a model ID.
func ClearResponseItems(messages []Message) {
	for i := range messages {
		messages[i].responseItems = nil
		messages[i].responseModel = ""
	}
}

type contentPart struct {
	Type     string       `json:"type"`
	Text     string       `json:"text,omitempty"`
	ImageURL *imageURLRef `json:"image_url,omitempty"`
}

type imageURLRef struct {
	URL string `json:"url"`
}

type messageWireMeta struct {
	Role             string     `json:"role"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
}

type messageWireOut struct {
	messageWireMeta
	Content any `json:"content"`
}

type messageWireIn struct {
	messageWireMeta
	Content json.RawMessage `json:"content"`
}

// MarshalJSON encodes Message using a plain string content when no images are
// attached, and an OpenAI-compatible multimodal content array when Images is non-empty.
func (m Message) MarshalJSON() ([]byte, error) {
	var content any = m.Content
	if len(m.Images) > 0 {
		parts := make([]contentPart, 0, len(m.Images)+1)
		if m.Content != "" {
			parts = append(parts, contentPart{Type: "text", Text: m.Content})
		}
		for _, img := range m.Images {
			parts = append(parts, contentPart{
				Type:     "image_url",
				ImageURL: &imageURLRef{URL: img.DataURL()},
			})
		}
		content = parts
	}
	return json.Marshal(messageWireOut{
		messageWireMeta: messageWireMeta{
			Role:             m.Role,
			ReasoningContent: m.ReasoningContent,
			ToolCalls:        m.ToolCalls,
			ToolCallID:       m.ToolCallID,
		},
		Content: content,
	})
}

// UnmarshalJSON decodes both plain string content and OpenAI multimodal content arrays.
func (m *Message) UnmarshalJSON(data []byte) error {
	var raw messageWireIn
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.Role = raw.Role
	m.responseModel, m.responseItems = "", nil
	m.ReasoningContent = raw.ReasoningContent
	m.ToolCalls = raw.ToolCalls
	m.ToolCallID = raw.ToolCallID
	m.Content = ""
	m.Images = nil

	c := bytes.TrimSpace(raw.Content)
	if len(c) == 0 || bytes.Equal(c, []byte("null")) {
		return nil
	}
	if c[0] == '"' {
		return json.Unmarshal(c, &m.Content)
	}
	if c[0] == '[' {
		var parts []contentPart
		if err := json.Unmarshal(c, &parts); err != nil {
			return err
		}
		var texts []string
		for _, p := range parts {
			switch p.Type {
			case "text":
				if p.Text != "" {
					texts = append(texts, p.Text)
				}
			case "image_url":
				if p.ImageURL != nil && p.ImageURL.URL != "" {
					m.Images = append(m.Images, parseImageURL(p.ImageURL.URL))
				}
			}
		}
		m.Content = strings.Join(texts, "\n")
		return nil
	}
	return nil
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolDef struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

type FunctionDef struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type ChatRequest struct {
	Model           string         `json:"model"`
	Messages        []Message      `json:"messages"`
	Tools           []ToolDef      `json:"tools,omitempty"`
	MaxTokens       int            `json:"max_tokens,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
	PromptCacheKey  string         `json:"prompt_cache_key,omitempty"`
	Stream          bool           `json:"stream"`
	StreamOptions   *StreamOptions `json:"stream_options,omitempty"`
}

type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

type CompletionTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// TokenCounts groups usage for requests without a provider-reported price.
type TokenCounts struct {
	Input  int `json:"input,omitempty"`
	Cached int `json:"cached,omitempty"`
	Output int `json:"output,omitempty"`
}

type Usage struct {
	PromptTokens            int                      `json:"prompt_tokens"`
	CompletionTokens        int                      `json:"completion_tokens"`
	PromptTokensDetails     *PromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
	PromptCacheHitTokens    int                      `json:"prompt_cache_hit_tokens,omitempty"`
	// Cost is the provider-reported USD cost when supplied (e.g. OpenRouter).
	Cost *float64 `json:"cost,omitempty"`
}

// CachedTokens returns the number of prompt tokens served from cache,
// supporting both OpenAI (prompt_tokens_details.cached_tokens) and
// DeepSeek/compatible (prompt_cache_hit_tokens) response formats.
func (u Usage) CachedTokens() int {
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		return u.PromptTokensDetails.CachedTokens
	}
	return u.PromptCacheHitTokens
}

// ReasoningTokens returns the number of completion tokens spent on reasoning,
// when reported by the provider.
func (u Usage) ReasoningTokens() int {
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens > 0 {
		return u.CompletionTokensDetails.ReasoningTokens
	}
	return 0
}
