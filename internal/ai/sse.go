package ai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"marginalia/internal/vault/pystr"
)

// maxStreamLine bounds a single line of a completion stream.
const maxStreamLine = 16 << 20

// streamUsage decodes token usage reported by OpenAI-compatible and Magpie
// completion streams (either OpenAI prompt_tokens_details.cached_tokens or
// Anthropic-style cache_read_input_tokens / cache_creation_input_tokens).
type streamUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	InputTokens         int `json:"input_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	OutputTokens        int `json:"output_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

// readUsage updates usage from the usage field of a chunk. The counts are only
// logged, so a field of an unexpected shape is ignored instead of failing the
// chunk, which may carry answer text.
func readUsage(raw json.RawMessage, usage *Usage) {
	var u *streamUsage
	if len(raw) > 0 && json.Unmarshal(raw, &u) == nil && u != nil {
		*usage = u.toUsage()
	}
}

func (u *streamUsage) toUsage() Usage {
	cached := u.CacheReadInputTokens
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > cached {
		cached = u.PromptTokensDetails.CachedTokens
	}
	write := u.CacheCreationInputTokens
	prompt := u.PromptTokens
	if prompt == 0 && u.InputTokens > 0 {
		// Anthropic reports uncached input_tokens separately from cached reads/writes.
		prompt = u.InputTokens + cached + write
	}
	if prompt < cached {
		prompt = cached
	}
	completion := u.CompletionTokens
	if completion == 0 {
		completion = u.OutputTokens
	}
	return Usage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		CachedTokens:     cached,
		CacheWriteTokens: write,
	}
}

// streamChunk is the part of a chat.completion.chunk the client reads.
type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content any `json:"content"`
		} `json:"delta"`
		FinishReason any `json:"finish_reason"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
	Error json.RawMessage `json:"error"`
}
type turnStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content          any `json:"content"`
			ReasoningContent any `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// readStream parses an OpenAI server-sent event stream the way the Python
// client did: every line starting with "data:" carries a JSON chunk (lines
// that do not parse are skipped), "[DONE]" ends the stream, and every
// non-empty choices[].delta.content string is passed to onDelta.
//
// Unlike the Python client, a chunk that carries an "error" object and no
// choices ends the stream with that error instead of being ignored.
//
// Errors from onDelta are returned unchanged; read errors go through
// readErr, which turns them into user-facing errors.
func readStream(body io.Reader, onDelta func(string) error, readErr func(error) error) error {
	_, _, err := readTextStream(body, onDelta, readErr)
	return err
}

// readTextStream is readStream that also returns the usage and the finish
// reason, "" when the service sent none.
func readTextStream(body io.Reader, onDelta func(string) error, readErr func(error) error) (usage Usage, finishReason string, err error) {
	err = scanSSE(body, readErr, func(data string) error {
		var chunk streamChunk
		if json.Unmarshal([]byte(data), &chunk) != nil {
			return nil
		}
		if len(chunk.Choices) == 0 {
			if msg := streamError(chunk.Error); msg != "" {
				return &Error{Message: "AI 返回错误：" + msg, Err: errReported}
			}
		}
		readUsage(chunk.Usage, &usage)
		for _, choice := range chunk.Choices {
			if delta, ok := choice.Delta.Content.(string); ok && delta != "" {
				if err := onDelta(delta); err != nil {
					return err
				}
			}
			if reason, ok := choice.FinishReason.(string); ok && reason != "" {
				finishReason = reason
			}
		}
		return nil
	})
	return usage, finishReason, err
}

// cutOff reports whether a finish reason says that the answer is not whole.
// These are the values in the documentation of OpenAI, DeepSeek, Mistral,
// OpenRouter and Zhipu, and the names Anthropic and Gemini use for "length",
// which some gateways pass on. Gemini adds a detail after a colon, as in
// "content_filter: RECITATION". A missing or unknown reason is not a sign of
// anything: many services send none.
func cutOff(finishReason string) bool {
	reason, _, _ := strings.Cut(strings.ToLower(finishReason), ":")
	switch strings.TrimSpace(reason) {
	case "length", "model_length", "max_tokens", "max_output_tokens", "model_context_window_exceeded",
		"content_filter", "sensitive", "error", "network_error", "aborted", "insufficient_system_resource":
		return true
	}
	return false
}

// readTurnStream parses an OpenAI SSE completion stream that may include both
// text deltas and incremental tool_calls fragments indexed by choice.delta.tool_calls[].index.
func readTurnStream(body io.Reader, onDelta func(string) error, readErr func(error) error) (TurnResult, error) {
	var content, reasoning strings.Builder
	var hasReasoning bool
	var calls []ToolCall
	var seen []bool
	var finishReason string
	var usage Usage

	err := scanSSE(body, readErr, func(data string) error {
		var chunk turnStreamChunk
		if json.Unmarshal([]byte(data), &chunk) != nil {
			return nil
		}
		if len(chunk.Choices) == 0 {
			if msg := streamError(chunk.Error); msg != "" {
				return &Error{Message: "AI 返回错误：" + msg, Err: errReported}
			}
		}
		readUsage(chunk.Usage, &usage)
		for _, choice := range chunk.Choices {
			if delta, ok := choice.Delta.Content.(string); ok && delta != "" {
				content.WriteString(delta)
				if onDelta != nil {
					if err := onDelta(delta); err != nil {
						return err
					}
				}
			}
			if delta, ok := choice.Delta.ReasoningContent.(string); ok {
				hasReasoning = true
				reasoning.WriteString(delta)
			}
			for _, tc := range choice.Delta.ToolCalls {
				if tc.Index < 0 {
					continue
				}
				for len(calls) <= tc.Index {
					calls = append(calls, ToolCall{})
					seen = append(seen, false)
				}
				seen[tc.Index] = true
				acc := &calls[tc.Index]
				if tc.ID != "" && acc.ID == "" {
					acc.ID = tc.ID
				}
				if tc.Type != "" && acc.Type == "" {
					acc.Type = tc.Type
				}
				acc.Function.Name += tc.Function.Name
				acc.Function.Arguments += tc.Function.Arguments
			}
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				finishReason = *choice.FinishReason
			}
		}
		return nil
	})

	var compact []ToolCall
	for i, tc := range calls {
		if !seen[i] {
			continue
		}
		if tc.Type == "" {
			tc.Type = "function"
		}
		compact = append(compact, tc)
	}
	res := TurnResult{
		Content:      content.String(),
		ToolCalls:    compact,
		FinishReason: finishReason,
		Usage:        usage,
	}
	if hasReasoning {
		text := reasoning.String()
		res.Reasoning = &text
	}
	return res, err
}

func scanSSE(body io.Reader, readErr func(error) error, onChunk func(data string) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), maxStreamLine)
	scanner.Split(scanLines)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := pystr.Strip(line[len("data:"):])
		if data == "[DONE]" {
			return nil
		}
		if err := onChunk(data); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return readErr(err)
	}
	return nil
}

// streamError extracts a message from the "error" member of a chunk:
// {"message": …}, a plain string, or any other non-null JSON value.
func streamError(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte("false")) {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var obj struct {
		Message any `json:"message"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if msg, ok := obj.Message.(string); ok && msg != "" {
			return msg
		}
	}
	return string(raw)
}

// scanLines splits like httpx's line decoder (and Python's str.splitlines
// for the characters that matter here): "\n", "\r\n" and a lone "\r" all end
// a line.
func scanLines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		if data[i] == '\n' {
			return i + 1, data[:i], nil
		}
		switch {
		case i+1 < len(data) && data[i+1] == '\n':
			return i + 2, data[:i], nil
		case i+1 < len(data) || atEOF:
			return i + 1, data[:i], nil
		default:
			return 0, nil, nil // a "\n" may follow the "\r"
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// SSEData encodes v as one server-sent event: "data: <json>\n\n". Like the
// Python backend (json.dumps(ensure_ascii=False)) it leaves non-ASCII text
// and HTML characters unescaped.
func SSEData(v any) ([]byte, error) {
	data, err := marshalJSON(v)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(data)+8)
	out = append(out, "data: "...)
	out = append(out, data...)
	return append(out, '\n', '\n'), nil
}

// marshalJSON is json.Marshal without HTML escaping.
func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
