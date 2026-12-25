// Package ai implements the AI features of Marginalia on top of any
// OpenAI-compatible chat API (Magpie's local gateway, CLIProxyAPI, OpenAI…):
// streaming chat with vault context, and the "organize the vault" agent that
// proposes a reviewable changeset which ApplyChangeset later writes.
//
// It is a port of the Python backend's ai.py. Prompts, context assembly,
// proposal rules, events and error texts are identical; the deliberate
// differences are listed in the package's contract (api-ai.md) and next to the
// code concerned.
package ai

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"marginalia/internal/chats"
	"marginalia/internal/config"
	"marginalia/internal/vault/pystr"
)

// Message is one OpenAI chat message ({"role", "content"}). It is the same
// type as chats.Message, so request bodies decode leniently: a non-string
// content is converted the way Python's str() did.
type Message = chats.Message

// Chat roles.
const (
	RoleSystem    = "system"
	RoleUser      = chats.RoleUser
	RoleAssistant = chats.RoleAssistant
	RoleTool      = "tool"
)

// Error is an AI failure with a user-facing (Chinese) message, the Python
// backend's AIError. The HTTP layer reports Message to the client as is.
type Error struct {
	Message    string // shown to the user
	StatusCode int    // HTTP status returned by the AI service, 0 if none
	Err        error  // underlying cause, if any
}

func (e *Error) Error() string { return e.Message }

// Unwrap returns the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// ErrNotConfigured is wrapped by the error returned when the client has no
// base URL, or no key for an endpoint that is not on the loopback interface.
var ErrNotConfigured = errors.New("ai: not configured")

// ErrCutOff is wrapped by the errors for an answer that began but is not
// whole: the connection broke, or Complete got a finish reason such as
// "length" or an error event after some text.
var ErrCutOff = errors.New("ai: answer cut off")

// errReported is wrapped by the error for an error event inside a stream.
var errReported = errors.New("ai: error event in the stream")

// errIdle is the cancellation cause used when the AI service stops sending.
var errIdle = errors.New("ai: read timeout")

// timeouts mirror httpx.Timeout: connect bounds the TCP connect and TLS
// handshake, write sending the request, read every wait for data from the
// service (the response headers, then each chunk of the body).
type timeouts struct {
	connect, write, read time.Duration
}

// The Python client's timeouts: httpx.AsyncClient(timeout=15) for the model
// list, Timeout(connect=10, read=300, write=30, pool=10) for completions.
var (
	modelsTimeouts = timeouts{connect: 15 * time.Second, write: 15 * time.Second, read: 15 * time.Second}
	streamTimeouts = timeouts{connect: 10 * time.Second, write: 30 * time.Second, read: 300 * time.Second}
)

// Options configures a Client.
type Options struct {
	// BaseURL is the API root including the version segment, for example
	// "http://127.0.0.1:3425/v1". A trailing slash is ignored.
	BaseURL string
	// APIKey returns the key sent as a Bearer token. It is called for every
	// request, so the key can be changed without rebuilding the client. A nil
	// func or an empty key sends no Authorization header, which loopback
	// gateways such as Magpie accept.
	APIKey func() string
	// KeyFile names the file the key is read from. It only appears in the
	// error reported when a remote endpoint has no key.
	KeyFile string
	// DefaultModel is used by requests that name no model.
	DefaultModel string
	// UserAgent is sent with every request ("Marginalia" when empty).
	UserAgent string
	// HTTPClient performs the requests. nil selects a shared client whose
	// transport applies the connect timeouts above and the proxy settings of
	// the environment (like httpx; loopback addresses are never proxied).
	HTTPClient *http.Client
}

// Client talks to an OpenAI-compatible API. It is immutable and safe for
// concurrent use; build a new one when the settings change.
type Client struct {
	baseURL         string
	apiKey          func() string
	keyFile         string
	defaultModel    string
	userAgent       string
	http            *http.Client
	models          timeouts // overridable in tests
	stream          timeouts
	wantsReasoning  bool         // see wantsReasoning
	rejectsCacheKey atomic.Bool  // the service refuses prompt_cache_key
	acceptsCacheKey acceptedKeys // conversations in which it took prompt_cache_key
}

// NewClient returns a client for opts.
func NewClient(opts Options) *Client {
	c := &Client{
		baseURL:      strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/"),
		apiKey:       opts.APIKey,
		keyFile:      opts.KeyFile,
		defaultModel: opts.DefaultModel,
		userAgent:    opts.UserAgent,
		http:         opts.HTTPClient,
		models:       modelsTimeouts,
		stream:       streamTimeouts,
	}
	c.wantsReasoning = wantsReasoning(c.baseURL)
	if c.apiKey == nil {
		c.apiKey = func() string { return "" }
	}
	if c.userAgent == "" {
		c.userAgent = "Marginalia"
	}
	if c.http == nil {
		c.http = &http.Client{Transport: sharedTransport()}
	}
	return c
}

// wantsReasoning reports whether the service at baseURL asks for the reasoning
// of earlier turns. Only DeepSeek's own API does so in its documentation: a
// request with tools has to carry the reasoning_content of the turns before it,
// or is refused with a 400 (https://api-docs.deepseek.com/guides/thinking_mode).
// Other services may send reasoning_content too, but never get it back.
func wantsReasoning(baseURL string) bool {
	u, err := url.Parse(baseURL)
	return err == nil && strings.EqualFold(u.Hostname(), "api.deepseek.com")
}

// NewFromSettings returns a client for the AI section of s. The key is read
// from s.AIAPIKeyFile() on every request.
func NewFromSettings(s config.Settings) *Client {
	return NewClient(Options{
		BaseURL:      s.AI.BaseURL,
		APIKey:       s.AIAPIKey,
		KeyFile:      s.AIAPIKeyFile(),
		DefaultModel: s.AI.DefaultModel,
	})
}

// BaseURL returns the API root without a trailing slash.
func (c *Client) BaseURL() string { return c.baseURL }

// DefaultModel returns the model used when a request names none.
func (c *Client) DefaultModel() string { return c.defaultModel }

// Configured reports whether requests can be attempted: a base URL is set and
// there is a key or the endpoint is on the loopback interface (the same rule
// as config.Settings.AIConfigured).
func (c *Client) Configured() bool { return c.check() == nil }

// check returns the "not configured" error for the current key, if any.
func (c *Client) check() error {
	if c.baseURL == "" {
		return &Error{Message: "AI 未配置：请先设置 AI 服务地址", Err: ErrNotConfigured}
	}
	if c.apiKey() == "" && !config.IsLoopbackURL(c.baseURL) {
		msg := "AI 未配置：请先设置 API Key"
		if c.keyFile != "" {
			msg = "AI 未配置：请把 API Key 写入 " + c.keyFile
		}
		return &Error{Message: msg, Err: ErrNotConfigured}
	}
	return nil
}

// ------------------------------------------------------------------ models

// Model is an entry of the service's model list.
type Model struct {
	ID string `json:"id"`
	// Label is a human-readable name: display_name, else magpie_label; ""
	// when the service sends neither (show the ID then).
	Label string `json:"label,omitempty"`
	// Detail is Magpie's magpie_label ("GPT-6.1-Sol · Codex"), which also
	// names the provider; "" when absent.
	Detail        string `json:"detail,omitempty"`
	OwnedBy       string `json:"owned_by,omitempty"`
	ContextLength int    `json:"context_length,omitempty"`
}

// excludedModelWords mark models that cannot chat (image generation,
// embeddings, speech, rerankers, video); ids containing one are left out.
var excludedModelWords = []string{"image", "embedding", "tts", "whisper", "rerank", "video"}

// Models lists the chat models the service offers, in the service's order.
// Ids containing excludedModelWords (case-insensitive) and models whose
// declared output modalities do not include text are left out.
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	resp, err := c.send(ctx, http.MethodGet, "/models", nil, c.models)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &Error{Message: fmt.Sprintf("获取模型列表失败（HTTP %d）", resp.StatusCode), StatusCode: resp.StatusCode}
	}
	var payload struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		if stop := interrupted(resp); stop != nil {
			return nil, stop
		}
		return nil, &Error{Message: "AI 服务返回的模型列表无法解析：" + err.Error(), Err: err}
	}
	models := []Model{}
	seen := map[string]bool{}
	for _, raw := range payload.Data {
		var entry struct {
			ID            any `json:"id"`
			DisplayName   any `json:"display_name"`
			MagpieLabel   any `json:"magpie_label"`
			OwnedBy       any `json:"owned_by"`
			ContextLength any `json:"context_length"`
			Modalities    any `json:"modalities"`
		}
		if json.Unmarshal(raw, &entry) != nil {
			continue // not an object
		}
		id := stringOf(entry.ID)
		if id == "" || seen[id] || excludedModel(id) || !outputsText(entry.Modalities) {
			continue
		}
		seen[id] = true
		model := Model{ID: id, Detail: stringOf(entry.MagpieLabel), OwnedBy: stringOf(entry.OwnedBy)}
		model.Label = stringOf(entry.DisplayName)
		if model.Label == "" {
			model.Label = model.Detail
		}
		if n, ok := entry.ContextLength.(float64); ok && n > 0 {
			model.ContextLength = int(n)
		}
		models = append(models, model)
	}
	return models, nil
}

// ModelIDs returns the ids of models, in order.
func ModelIDs(models []Model) []string {
	ids := make([]string, len(models))
	for i, m := range models {
		ids[i] = m.ID
	}
	return ids
}

// ModelLabels maps each model id that has a Label to it.
func ModelLabels(models []Model) map[string]string {
	labels := map[string]string{}
	for _, m := range models {
		if m.Label != "" {
			labels[m.ID] = m.Label
		}
	}
	return labels
}

func excludedModel(id string) bool {
	lower := strings.ToLower(id)
	for _, word := range excludedModelWords {
		if strings.Contains(lower, word) {
			return true
		}
	}
	return false
}

// outputsText reports whether a model's "modalities" entry allows text
// output. Services that do not declare output modalities are assumed to.
func outputsText(modalities any) bool {
	m, ok := modalities.(map[string]any)
	if !ok {
		return true
	}
	outputs, ok := m["output"].([]any)
	if !ok || len(outputs) == 0 {
		return true
	}
	for _, out := range outputs {
		if out == "text" {
			return true
		}
	}
	return false
}

// stringOf returns v trimmed when it is a string, else "".
func stringOf(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// ------------------------------------------------------------- completions

// ToolDef describes one OpenAI function tool passed in a completion request.
type ToolDef struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction describes the function signature of a ToolDef.
type ToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

// ToolCall is one function call returned by an assistant turn.
type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction holds the called tool name and raw JSON arguments string.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolMessage is one message in a multi-turn tool-calling conversation.
type ToolMessage struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
	// ReasoningContent is TurnResult.Reasoning of an assistant turn, for the
	// service and model that produced it. nil sends no field.
	ReasoningContent *string `json:"reasoning_content,omitempty"`
}

// textToolMessage builds a ToolMessage carrying plain text content.
func textToolMessage(role, content string) ToolMessage {
	return ToolMessage{Role: role, Content: &content}
}

// Usage holds token counts reported by an OpenAI-compatible or Magpie stream.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
	CacheWriteTokens int
}

// TurnResult is the accumulated output of one StreamTurn call.
type TurnResult struct {
	Content      string
	ToolCalls    []ToolCall
	FinishReason string
	Usage        Usage
	// Reasoning is the model's reasoning when the service wants it back with
	// the results of the tool calls, else nil. It is not for the user, the
	// chat file or the log.
	Reasoning *string
	// Accepted is whether the service took the request (HTTP 200), even when
	// the answer then broke off.
	Accepted bool
}

// sessionKey carries the conversation or agent session ID through context.
type sessionKey struct{}

// WithSession attaches a stable session identifier to ctx. Client forwards it
// as the X-Session-Id header (used by Magpie for session grouping, sticky
// upstream affinity and conversation IDs) and as prompt_cache_key in the
// request body (used by Magpie, OpenAI and compatible routers for prompt-cache
// routing). Empty or invalid identifiers leave ctx unchanged.
func WithSession(ctx context.Context, id string) context.Context {
	id = sanitizeSessionID(id)
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionKey{}, id)
}

// SessionFromContext returns the session identifier attached by WithSession,
// or "" when none was set.
func SessionFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(sessionKey{}).(string)
	return s
}

// sanitizeSessionID normalises an arbitrary session identifier into a safe
// printable ASCII token of at most 64 bytes (valid for HTTP headers and
// OpenAI's prompt_cache_key).
func sanitizeSessionID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	ascii := true
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x21 || raw[i] > 0x7e {
			ascii = false
			break
		}
	}
	if ascii && len(raw) <= 64 {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return "marginalia-" + hex.EncodeToString(sum[:16])
}

// newSessionID generates a random session identifier with the given prefix.
func newSessionID(prefix string) string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())))
		return prefix + "-" + hex.EncodeToString(sum[:16])
	}
	return prefix + "-" + hex.EncodeToString(buf[:])
}

// chatRequest is the body of POST /chat/completions.
type chatRequest struct {
	Model          string    `json:"model"`
	Messages       []Message `json:"messages"`
	Stream         bool      `json:"stream"`
	PromptCacheKey string    `json:"prompt_cache_key,omitempty"`
}

// toolChatRequest is the body of POST /chat/completions with tool calling.
type toolChatRequest struct {
	Model          string        `json:"model"`
	Messages       []ToolMessage `json:"messages"`
	Tools          []ToolDef     `json:"tools,omitempty"`
	Stream         bool          `json:"stream"`
	PromptCacheKey string        `json:"prompt_cache_key,omitempty"`
}

// cacheKeyFor returns the prompt_cache_key to send for ctx, or "" when no
// session is attached or this upstream previously rejected prompt_cache_key.
func (c *Client) cacheKeyFor(ctx context.Context) string {
	if c.rejectsCacheKey.Load() {
		return ""
	}
	return SessionFromContext(ctx)
}

// Stream sends a streaming chat completion and calls onDelta with every
// piece of generated text, in order. model "" selects the default model.
// It returns when the service sends [DONE] or closes the stream, when
// onDelta fails (its error is returned) or when ctx ends (ctx.Err()).
func (c *Client) Stream(ctx context.Context, model string, messages []Message, onDelta func(delta string) error) error {
	_, err := c.streamText(ctx, model, messages, onDelta)
	return err
}

// streamText is Stream that also returns the finish reason, "" when the
// service sent none.
func (c *Client) streamText(ctx context.Context, model string, messages []Message, onDelta func(delta string) error) (finishReason string, err error) {
	if model == "" {
		model = c.defaultModel
	}
	if messages == nil {
		messages = []Message{}
	}
	cacheKey := c.cacheKeyFor(ctx)
	req := chatRequest{Model: model, Messages: messages, Stream: true, PromptCacheKey: cacheKey}
	r := completion{model: model, body: req}
	if cacheKey != "" {
		plain := req
		plain.PromptCacheKey = ""
		r.withoutKey = plain
	}
	var usage Usage
	err = c.streamChat(ctx, r, onDelta, func(body io.Reader, onDelta func(string) error, readErr func(error) error) error {
		var rerr error
		usage, finishReason, rerr = readTextStream(body, onDelta, readErr)
		return rerr
	})
	if err == nil {
		logUsage(model, SessionFromContext(ctx), usage)
	}
	return finishReason, err
}

// StreamTurn sends a streaming chat completion with optional tool definitions,
// forwarding text deltas to onDelta and returning the accumulated assistant
// text, tool calls and finish reason.
func (c *Client) StreamTurn(ctx context.Context, model string, messages []ToolMessage, tools []ToolDef, onDelta func(string) error) (TurnResult, error) {
	if model == "" {
		model = c.defaultModel
	}
	if messages == nil {
		messages = []ToolMessage{}
	}
	cacheKey := c.cacheKeyFor(ctx)
	req := toolChatRequest{Model: model, Messages: messages, Tools: tools, Stream: true, PromptCacheKey: cacheKey}
	r := completion{model: model, body: req}
	if cacheKey != "" {
		plain := req
		plain.PromptCacheKey = ""
		r.withoutKey = plain
	}
	var res TurnResult
	err := c.streamChat(ctx, r, onDelta, func(body io.Reader, onDelta func(string) error, readErr func(error) error) error {
		var rerr error
		res, rerr = readTurnStream(body, onDelta, readErr)
		res.Accepted = true
		return rerr
	})
	if !c.wantsReasoning {
		res.Reasoning = nil
	}
	if err == nil {
		logUsage(model, SessionFromContext(ctx), res.Usage)
	}
	return res, err
}

// completion is one streaming request to /chat/completions.
type completion struct {
	model      string
	body       any
	withoutKey any // body without prompt_cache_key; nil when body has none
}

// streamReader reads a completion stream, passes its text to onDelta and turns
// read errors into user-facing ones with readErr.
type streamReader func(body io.Reader, onDelta func(string) error, readErr func(error) error) error

// streamChat sends r and hands the answer to read. Some services refuse
// prompt_cache_key, so a request that carries it is sent once more without it
// when the error names the field, or when the status is 400 or 422, because
// not every service says what it refused. It is never repeated once text has
// been passed on.
//
// The key is left out from then on unless the second request is a bad one too.
// Once a request with the key has been answered in a conversation, unnamed
// errors in it have another cause and are not repeated. A failure proves
// nothing about the key, so it is not remembered.
func (c *Client) streamChat(ctx context.Context, r completion, onDelta func(string) error, read streamReader) error {
	started := false
	forward := func(delta string) error {
		started = true
		if onDelta == nil {
			return nil
		}
		return onDelta(delta)
	}
	status, detail, err := c.attempt(ctx, r.body, forward, read)
	named := strings.Contains(strings.ToLower(detail), "prompt_cache_key")
	key := acceptedKey{r.model, SessionFromContext(ctx)}
	if r.withoutKey != nil && status == http.StatusOK && !named {
		c.acceptsCacheKey.add(key)
	}
	if err == nil || started || r.withoutKey == nil {
		return err
	}
	if !named {
		if !badRequest(status) || c.acceptsCacheKey.has(key) {
			return err
		}
	}

	status, _, retryErr := c.attempt(ctx, r.withoutKey, forward, read)
	switch {
	case status == http.StatusOK:
		c.rejectsCacheKey.Store(true)
		return retryErr
	case ctx.Err() != nil:
		return ctx.Err()
	case badRequest(status):
		return retryErr
	case status != 0:
		c.rejectsCacheKey.Store(true)
	}
	return err // a busy or unreachable service says nothing about the question
}

// acceptedKey is a conversation with a model. The model alone would not do: a
// gateway may serve one name from several services, but keeps a conversation on
// one of them.
type acceptedKey struct{ model, session string }

// maxAcceptedKeys bounds acceptedKeys in a server that runs for long.
const maxAcceptedKeys = 1000

// acceptedKeys is a bounded set, safe for concurrent use. It is emptied when
// full: forgetting an entry costs at most one more request.
type acceptedKeys struct {
	mu  sync.Mutex
	set map[acceptedKey]struct{}
}

func (a *acceptedKeys) has(k acceptedKey) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.set[k]
	return ok
}

func (a *acceptedKeys) add(k acceptedKey) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.set[k]; ok {
		return
	}
	if a.set == nil || len(a.set) >= maxAcceptedKeys {
		a.set = map[acceptedKey]struct{}{}
	}
	a.set[k] = struct{}{}
}

func badRequest(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusUnprocessableEntity
}

// attempt sends one completion request and reads its answer. It returns the
// HTTP status (0 without a response) and, when the service reported an error,
// what it said.
func (c *Client) attempt(ctx context.Context, body any, onDelta func(string) error, read streamReader) (status int, detail string, err error) {
	resp, err := c.send(ctx, http.MethodPost, "/chat/completions", body, c.stream)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		head, _ := io.ReadAll(io.LimitReader(resp.Body, 4096)) // 300 code points are at most 1200 bytes
		detail = pystr.Decode(head)
		return resp.StatusCode, detail, &Error{
			Message:    fmt.Sprintf("AI 请求失败（HTTP %d）：%s", resp.StatusCode, pystr.Head(detail, 300)),
			StatusCode: resp.StatusCode,
		}
	}
	err = read(resp.Body, onDelta, func(err error) error {
		if stop := interrupted(resp); stop != nil {
			return stop
		}
		return &Error{Message: "读取 AI 响应失败：" + err.Error(), Err: errors.Join(ErrCutOff, err)}
	})
	if err != nil {
		detail = err.Error()
	}
	return resp.StatusCode, detail, err
}

func logUsage(model, session string, u Usage) {
	if u.PromptTokens <= 0 && u.CachedTokens <= 0 && u.CacheWriteTokens <= 0 {
		return
	}
	hitPct := 0
	if u.PromptTokens > 0 {
		hitPct = (u.CachedTokens * 100) / u.PromptTokens
	}
	args := []any{
		"model", model,
		"prompt_tokens", u.PromptTokens,
		"cached_tokens", u.CachedTokens,
		"cache_write_tokens", u.CacheWriteTokens,
		"completion_tokens", u.CompletionTokens,
		"cache_hit_pct", hitPct,
	}
	if session != "" {
		args = append(args, "session", session)
	}
	slog.Info("ai: usage", args...)
}

// Complete is Stream collecting the whole answer. An answer that the service
// says is not whole, or that an error event breaks off, is an error wrapping
// ErrCutOff.
func (c *Client) Complete(ctx context.Context, model string, messages []Message) (string, error) {
	var out strings.Builder
	reason, err := c.streamText(ctx, model, messages, func(delta string) error {
		out.WriteString(delta)
		return nil
	})
	if errors.Is(err, errReported) && out.Len() > 0 {
		return "", &Error{Message: err.Error(), Err: errors.Join(ErrCutOff, err)}
	}
	if err != nil {
		return "", err
	}
	if cutOff(reason) {
		return "", &Error{Message: "AI 没有写完回答就停了（" + reason + "），请缩小任务范围或换一个模型再试", Err: ErrCutOff}
	}
	return out.String(), nil
}

// ---------------------------------------------------------------- transport

// send performs a request against the API with the given timeouts. JSON
// bodies are encoded from body (nil sends none). The response body enforces
// t.read between chunks and releases the request's resources when closed.
func (c *Client) send(ctx context.Context, method, endpoint string, body any, t timeouts) (*http.Response, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}

	reqCtx, cancel := context.WithCancelCause(ctx)
	reqCtx = context.WithValue(reqCtx, dialTimeoutKey{}, t.connect)
	// Until the response headers arrive the request may spend its connect,
	// write and read allowances; afterwards each body read gets t.read.
	timer := time.AfterFunc(t.connect+t.write+t.read, func() { cancel(errIdle) })
	release := func() {
		timer.Stop()
		cancel(nil)
	}

	req, err := http.NewRequestWithContext(reqCtx, method, c.baseURL+endpoint, reader)
	if err != nil {
		release()
		return nil, &Error{Message: "AI 服务地址无效：" + c.baseURL, Err: err}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", c.userAgent)
	if sid := SessionFromContext(ctx); sid != "" {
		req.Header.Set("X-Session-Id", sid)
	}
	if key := c.apiKey(); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		cause := context.Cause(reqCtx)
		release()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(cause, errIdle) {
			return nil, timeoutError(t)
		}
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err // drop the "Post <url>:" prefix; the base URL is in the message
		}
		return nil, &Error{Message: fmt.Sprintf("无法连接 AI 服务（%s）：%v", c.baseURL, err), Err: err}
	}
	timer.Reset(t.read)
	resp.Body = &watchedBody{ReadCloser: resp.Body, timer: timer, t: t, ctx: ctx, reqCtx: reqCtx, release: release}
	return resp, nil
}

func timeoutError(t timeouts) error {
	return &Error{
		Message: fmt.Sprintf("AI 服务响应超时（%d 秒内没有收到数据）", int(t.read/time.Second)),
		Err:     context.DeadlineExceeded,
	}
}

// watchedBody is a response body that cancels the request when no data
// arrives for t.read (httpx's read timeout) and frees it on Close.
type watchedBody struct {
	io.ReadCloser
	timer   *time.Timer
	t       timeouts
	ctx     context.Context // the caller's context
	reqCtx  context.Context // the request's context (cancelled on idle)
	release func()
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(b.t.read)
	}
	return n, err
}

func (b *watchedBody) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
}

// interrupted explains why reading resp's body failed when the request was
// stopped rather than broken: the caller's context error, or the read
// timeout. It returns nil otherwise.
func interrupted(resp *http.Response) error {
	b, ok := resp.Body.(*watchedBody)
	switch {
	case !ok:
		return nil
	case b.ctx.Err() != nil:
		return b.ctx.Err()
	case errors.Is(context.Cause(b.reqCtx), errIdle):
		return timeoutError(b.t)
	}
	return nil
}

// dialTimeoutKey carries the connect timeout of a request to the dialer.
type dialTimeoutKey struct{}

// sharedTransport is the transport of clients built without an HTTPClient.
// It is shared so that rebuilding a client on a settings change keeps the
// connection pool.
var sharedTransport = sync.OnceValue(func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		timeout, _ := ctx.Value(dialTimeoutKey{}).(time.Duration)
		if timeout <= 0 {
			timeout = streamTimeouts.connect
		}
		dialer := net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
		return dialer.DialContext(ctx, network, addr)
	}
	transport.TLSHandshakeTimeout = 10 * time.Second
	return transport
})
