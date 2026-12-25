package ai

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"marginalia/internal/config"
)

// fakeOpenAI is an OpenAI-compatible test server. /v1/models answers with
// models (or modelsStatus); /v1/chat/completions is handled by chat.
type fakeOpenAI struct {
	*httptest.Server

	mu           sync.Mutex
	requests     []fakeRequest
	models       string
	modelsStatus int
	chat         func(w http.ResponseWriter, r *http.Request, body chatRequest)
}

type fakeRequest struct {
	Method, Path, Auth, ContentType, UserAgent, SessionID string
	Body                                                  chatRequest
}

func newFakeOpenAI(t *testing.T) *fakeOpenAI {
	t.Helper()
	f := &fakeOpenAI{models: `{"object":"list","data":[]}`}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeOpenAI) serve(w http.ResponseWriter, r *http.Request) {
	rec := fakeRequest{
		Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"),
		ContentType: r.Header.Get("Content-Type"), UserAgent: r.Header.Get("User-Agent"),
		SessionID: r.Header.Get("X-Session-Id"),
	}
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&rec.Body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	f.mu.Lock()
	f.requests = append(f.requests, rec)
	chat, models, status := f.chat, f.models, f.modelsStatus
	f.mu.Unlock()

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		if status != 0 {
			http.Error(w, "nope", status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, models)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" && chat != nil:
		w.Header().Set("Content-Type", "text/event-stream")
		chat(w, r, rec.Body)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeOpenAI) setChat(fn func(w http.ResponseWriter, r *http.Request, body chatRequest)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chat = fn
}

func (f *fakeOpenAI) setModels(body string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.models, f.modelsStatus = body, status
}

func (f *fakeOpenAI) recorded() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

// client returns a Client for the fake server with the given key.
func (f *fakeOpenAI) client(key string) *Client {
	return NewClient(Options{
		BaseURL:      f.URL + "/v1/",
		APIKey:       func() string { return key },
		DefaultModel: "group/default",
	})
}

// writeSSE writes raw stream text and flushes it to the client.
func writeSSE(w http.ResponseWriter, text string) {
	io.WriteString(w, text)
	w.(http.Flusher).Flush()
}

// deltaEvent is one SSE event carrying content.
func deltaEvent(content string) string {
	data, _ := json.Marshal(map[string]any{
		"id": "chatcmpl-1", "object": "chat.completion.chunk",
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": content}}},
	})
	return "data: " + string(data) + "\n\n"
}

// streamDeltas answers a completion with the given pieces and [DONE].
func streamDeltas(pieces ...string) func(http.ResponseWriter, *http.Request, chatRequest) {
	return func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		for _, p := range pieces {
			writeSSE(w, deltaEvent(p))
		}
		writeSSE(w, "data: [DONE]\n\n")
	}
}

func collect(t *testing.T, c *Client, model string, messages []Message) ([]string, error) {
	t.Helper()
	var deltas []string
	err := c.Stream(context.Background(), model, messages, func(d string) error {
		deltas = append(deltas, d)
		return nil
	})
	return deltas, err
}

func TestStreamParsesServerSentEvents(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		writeSSE(w, ": keep-alive\n\n")
		writeSSE(w, "event: message\n"+`data: {"choices":[{"delta":{"role":"assistant"}}]}`+"\n\n")
		writeSSE(w, `data: {"choices":[{"delta":{"content":"你好"}}]}`+"\r\n\r\n")
		writeSSE(w, "data:not json\n\n")
		writeSSE(w, `data: {"choices":[]}`+"\n\n")
		writeSSE(w, `data:{"choices":[{"delta":{"content":"，"}},{"delta":{"content":"世"}}]}`+"\n")
		half := `data: {"choices":[{"delta":{"content":"界"}}]}`
		writeSSE(w, half[:20]) // a line split across network writes
		writeSSE(w, half[20:]+"\n\n")
		writeSSE(w, `data: {"choices":[{"delta":{"content":null}},{"delta":{"content":["x"]}}]}`+"\n\n")
		writeSSE(w, `data: {"choices":[{"delta":{"content":"!"}, "finish_reason":"stop"}], "usage":{"total_tokens":3}}`+"\n\n")
		writeSSE(w, "data: [DONE]\n\n")
		writeSSE(w, deltaEvent("after done"))
	})
	messages := []Message{{Role: RoleSystem, Content: "sys"}, {Role: RoleUser, Content: "hi <&>"}}
	deltas, err := collect(t, f.client("sk-test"), "", messages)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"你好", "，", "世", "界", "!"}; !reflect.DeepEqual(deltas, want) {
		t.Errorf("deltas = %q, want %q", deltas, want)
	}

	reqs := f.recorded()
	if len(reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Method != http.MethodPost || r.Path != "/v1/chat/completions" {
		t.Errorf("request %s %s", r.Method, r.Path)
	}
	if r.Auth != "Bearer sk-test" || r.ContentType != "application/json" || r.UserAgent != "Marginalia" {
		t.Errorf("headers: auth %q, content type %q, user agent %q", r.Auth, r.ContentType, r.UserAgent)
	}
	want := chatRequest{Model: "group/default", Messages: messages, Stream: true}
	if !reflect.DeepEqual(r.Body, want) {
		t.Errorf("body = %+v, want %+v", r.Body, want)
	}
}

func TestStreamUsesRequestedModel(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(streamDeltas("ok"))
	if _, err := collect(t, f.client("k"), "codex/gpt-6.1-sol", nil); err != nil {
		t.Fatal(err)
	}
	body := f.recorded()[0].Body
	if body.Model != "codex/gpt-6.1-sol" || body.Messages == nil || len(body.Messages) != 0 {
		t.Errorf("body = %+v", body)
	}
}

func TestCompleteJoinsDeltas(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(streamDeltas("# Ti", "tle\n", "", "body"))
	got, err := f.client("k").Complete(context.Background(), "m", []Message{{Role: RoleUser, Content: "x"}})
	if err != nil || got != "# Title\nbody" {
		t.Errorf("Complete = %q, %v", got, err)
	}
}

func TestStreamHTTPError(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, strings.Repeat("错", 400))
	})
	deltas, err := collect(t, f.client("k"), "m", nil)
	var aiErr *Error
	if !errors.As(err, &aiErr) {
		t.Fatalf("error %v (%T), want *Error", err, err)
	}
	want := "AI 请求失败（HTTP 502）：" + strings.Repeat("错", 300)
	if aiErr.Message != want || aiErr.StatusCode != http.StatusBadGateway || len(deltas) != 0 {
		t.Errorf("error = %q (status %d), deltas %q", aiErr.Message, aiErr.StatusCode, deltas)
	}
}

func TestStreamHTTPErrorInvalidUTF8(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte("rate \xff limited"))
	})
	_, err := collect(t, f.client("k"), "m", nil)
	if err == nil || err.Error() != "AI 请求失败（HTTP 429）：rate � limited" {
		t.Errorf("error = %v", err)
	}
}

func TestStreamErrorChunk(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		writeSSE(w, deltaEvent("partial"))
		writeSSE(w, `data: {"error":{"message":"quota exceeded","type":"insufficient_quota"}}`+"\n\n")
		writeSSE(w, deltaEvent("never"))
	})
	deltas, err := collect(t, f.client("k"), "m", nil)
	if err == nil || err.Error() != "AI 返回错误：quota exceeded" {
		t.Errorf("error = %v", err)
	}
	if !reflect.DeepEqual(deltas, []string{"partial"}) {
		t.Errorf("deltas = %q", deltas)
	}
}

func TestStreamErrorValues(t *testing.T) {
	for raw, want := range map[string]string{
		`"plain"`:         "plain",
		`{"message":"m"}`: "m",
		`{"code":42}`:     `{"code":42}`,
		`null`:            "",
		`false`:           "",
		``:                "",
		`{"message":""}`:  `{"message":""}`,
	} {
		if got := streamError(json.RawMessage(raw)); got != want {
			t.Errorf("streamError(%s) = %q, want %q", raw, got, want)
		}
	}
}

func TestStreamCallbackErrorStops(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(streamDeltas("a", "b", "c"))
	stop := errors.New("client went away")
	calls := 0
	err := f.client("k").Stream(context.Background(), "m", nil, func(string) error {
		calls++
		return stop
	})
	if !errors.Is(err, stop) || calls != 1 {
		t.Errorf("err = %v after %d calls", err, calls)
	}
}

func TestStreamContextCanceled(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(func(w http.ResponseWriter, r *http.Request, _ chatRequest) {
		writeSSE(w, deltaEvent("first"))
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var got []string
	err := f.client("k").Stream(ctx, "m", nil, func(d string) error {
		got = append(got, d)
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v (%T), want context.Canceled", err, err)
	}
	if !reflect.DeepEqual(got, []string{"first"}) {
		t.Errorf("deltas = %q", got)
	}
}

func TestStreamReadTimeout(t *testing.T) {
	f := newFakeOpenAI(t)
	release := make(chan struct{})
	defer close(release)
	f.setChat(func(w http.ResponseWriter, r *http.Request, _ chatRequest) {
		writeSSE(w, deltaEvent("first"))
		select { // stall without closing the stream
		case <-r.Context().Done():
		case <-release:
		}
	})
	c := f.client("k")
	c.stream = timeouts{connect: time.Second, write: time.Second, read: 150 * time.Millisecond}
	start := time.Now()
	deltas, err := collect(t, c, "m", nil)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "AI 服务响应超时") {
		t.Errorf("err = %v, want a read timeout", err)
	}
	if !reflect.DeepEqual(deltas, []string{"first"}) {
		t.Errorf("deltas = %q", deltas)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("timeout took %v", elapsed)
	}
}

func TestStreamTimeoutBeforeHeaders(t *testing.T) {
	f := newFakeOpenAI(t)
	release := make(chan struct{})
	defer close(release)
	f.setChat(func(w http.ResponseWriter, r *http.Request, _ chatRequest) {
		select { // never send the headers
		case <-r.Context().Done():
		case <-release:
		}
	})
	c := f.client("k")
	c.stream = timeouts{connect: 50 * time.Millisecond, write: 50 * time.Millisecond, read: 100 * time.Millisecond}
	_, err := collect(t, c, "m", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want a timeout", err)
	}
}

func TestStreamSlowButSteadyIsNotATimeout(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		for i := range 4 {
			time.Sleep(60 * time.Millisecond)
			writeSSE(w, deltaEvent(fmt.Sprint(i)))
		}
		writeSSE(w, "data: [DONE]\n\n")
	})
	c := f.client("k")
	// The whole answer takes longer than read, but no single wait does.
	c.stream = timeouts{connect: time.Second, write: time.Second, read: 150 * time.Millisecond}
	deltas, err := collect(t, c, "m", nil)
	if err != nil || strings.Join(deltas, "") != "0123" {
		t.Errorf("deltas %q, err %v", deltas, err)
	}
}

func TestConnectionRefused(t *testing.T) {
	f := newFakeOpenAI(t)
	c := f.client("k")
	f.Close()
	_, err := collect(t, c, "m", nil)
	var aiErr *Error
	if !errors.As(err, &aiErr) || !strings.HasPrefix(aiErr.Message, "无法连接 AI 服务（"+f.URL+"/v1）：") {
		t.Errorf("err = %v", err)
	}
	if _, err := c.Models(context.Background()); err == nil || !strings.HasPrefix(err.Error(), "无法连接 AI 服务") {
		t.Errorf("Models err = %v", err)
	}
}

func TestAPIKeyIsReadPerRequestAndOptional(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(streamDeltas("ok"))
	var key atomic.Value
	key.Store("")
	var reads atomic.Int32
	c := NewClient(Options{BaseURL: f.URL + "/v1", APIKey: func() string {
		reads.Add(1)
		return key.Load().(string)
	}})
	if !c.Configured() {
		t.Error("a loopback endpoint without a key should count as configured")
	}
	if _, err := collect(t, c, "m", nil); err != nil {
		t.Fatal(err)
	}
	key.Store("rotated")
	if _, err := collect(t, c, "m", nil); err != nil {
		t.Fatal(err)
	}
	reqs := f.recorded()
	if reqs[0].Auth != "" {
		t.Errorf("Authorization %q sent without a key", reqs[0].Auth)
	}
	if reqs[1].Auth != "Bearer rotated" {
		t.Errorf("Authorization = %q after rotation", reqs[1].Auth)
	}
	if reads.Load() < 2 {
		t.Errorf("key read %d times", reads.Load())
	}
}

func TestNotConfigured(t *testing.T) {
	ctx := context.Background()
	remote := NewClient(Options{BaseURL: "https://api.example.com/v1", KeyFile: "/data/ai_api_key"})
	_, err := remote.Models(ctx)
	if !errors.Is(err, ErrNotConfigured) || err.Error() != "AI 未配置：请把 API Key 写入 /data/ai_api_key" {
		t.Errorf("remote without key: %v", err)
	}
	if remote.Configured() {
		t.Error("remote endpoint without key reported as configured")
	}
	err = remote.Stream(ctx, "m", nil, func(string) error { return nil })
	if !errors.Is(err, ErrNotConfigured) {
		t.Errorf("Stream: %v", err)
	}

	empty := NewClient(Options{APIKey: func() string { return "k" }})
	if _, err := empty.Complete(ctx, "m", nil); !errors.Is(err, ErrNotConfigured) || err.Error() != "AI 未配置：请先设置 AI 服务地址" {
		t.Errorf("no base URL: %v", err)
	}
	noFile := NewClient(Options{BaseURL: "https://api.example.com/v1"})
	if _, err := noFile.Models(ctx); err == nil || err.Error() != "AI 未配置：请先设置 API Key" {
		t.Errorf("no key file: %v", err)
	}
	withKey := NewClient(Options{BaseURL: "https://api.example.com/v1/", APIKey: func() string { return "k" }})
	if !withKey.Configured() || withKey.BaseURL() != "https://api.example.com/v1" {
		t.Errorf("Configured %v, BaseURL %q", withKey.Configured(), withKey.BaseURL())
	}
}

func TestNewFromSettings(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(streamDeltas("ok"))
	s := config.Defaults(config.ModeDesktop)
	s.DataDir = t.TempDir()
	s.AI.BaseURL = f.URL + "/v1"
	s.AI.DefaultModel = "group/gpt-sol-main"
	c := NewFromSettings(s)
	if c.DefaultModel() != "group/gpt-sol-main" {
		t.Errorf("DefaultModel = %q", c.DefaultModel())
	}
	if err := s.SetAIAPIKey("magpie"); err != nil {
		t.Fatal(err)
	}
	if _, err := collect(t, c, "", nil); err != nil {
		t.Fatal(err)
	}
	r := f.recorded()[0]
	if r.Auth != "Bearer magpie" || r.Body.Model != "group/gpt-sol-main" {
		t.Errorf("auth %q, model %q", r.Auth, r.Body.Model)
	}

	s.AI.BaseURL = "https://api.example.com/v1"
	if err := s.SetAIAPIKey(""); err != nil {
		t.Fatal(err)
	}
	want := "AI 未配置：请把 API Key 写入 " + filepath.Join(s.DataDir, "ai_api_key")
	if _, err := NewFromSettings(s).Models(context.Background()); err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
}

// magpieModels is shaped like the /v1/models answer of Magpie's gateway,
// plus entries a generic provider might send.
const magpieModels = `{"object":"list","data":[
 {"id":"group/default","display_name":"default","magpie_label":"default · routing group","context_length":1000000,"owned_by":"llmhub","modalities":{"input":["text","image"]},"object":"model"},
 {"id":"codex/gpt-6.1-sol","display_name":"GPT-6.1-Sol","magpie_label":"GPT-6.1-Sol · Codex","context_length":1000000,"owned_by":"codex","modalities":{"input":["text","image"],"output":["text"]}},
 {"id":"llmhub/coder390","magpie_label":"coder390 · LLMHUB","modalities":null},
 {"id":"gpt-4o"},
 {"id":"gpt-image-1","display_name":"GPT Image"},
 {"id":"text-embedding-3-small"},
 {"id":"tts-1-hd"},
 {"id":"whisper-1"},
 {"id":"bge-reranker-v2"},
 {"id":"Sora-Video"},
 {"id":"FLUX-Image-Pro"},
 {"id":"painter","modalities":{"output":["image"]}},
 {"id":"group/default","display_name":"duplicate"},
 {"id":42},
 {"display_name":"no id"},
 "not an object",
 {"id":"  "}
]}`

func TestModels(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setModels(magpieModels, 0)
	models, err := f.client("magpie").Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Model{
		{ID: "group/default", Label: "default", Detail: "default · routing group", OwnedBy: "llmhub", ContextLength: 1000000},
		{ID: "codex/gpt-6.1-sol", Label: "GPT-6.1-Sol", Detail: "GPT-6.1-Sol · Codex", OwnedBy: "codex", ContextLength: 1000000},
		{ID: "llmhub/coder390", Label: "coder390 · LLMHUB", Detail: "coder390 · LLMHUB"},
		{ID: "gpt-4o"},
	}
	if !reflect.DeepEqual(models, want) {
		t.Errorf("Models =\n%+v\nwant\n%+v", models, want)
	}
	if ids := ModelIDs(models); !reflect.DeepEqual(ids, []string{"group/default", "codex/gpt-6.1-sol", "llmhub/coder390", "gpt-4o"}) {
		t.Errorf("ModelIDs = %q", ids)
	}
	wantLabels := map[string]string{"group/default": "default", "codex/gpt-6.1-sol": "GPT-6.1-Sol", "llmhub/coder390": "coder390 · LLMHUB"}
	if labels := ModelLabels(models); !reflect.DeepEqual(labels, wantLabels) {
		t.Errorf("ModelLabels = %v", labels)
	}
	r := f.recorded()[0]
	if r.Method != http.MethodGet || r.Path != "/v1/models" || r.Auth != "Bearer magpie" || r.ContentType != "" {
		t.Errorf("request %+v", r)
	}
}

func TestModelsEmptyAndErrors(t *testing.T) {
	ctx := context.Background()
	f := newFakeOpenAI(t)

	f.setModels(`{"object":"list"}`, 0)
	if models, err := f.client("k").Models(ctx); err != nil || models == nil || len(models) != 0 {
		t.Errorf("no data: %v, %v", models, err)
	}

	f.setModels(`<html>not json</html>`, 0)
	if _, err := f.client("k").Models(ctx); err == nil || !strings.HasPrefix(err.Error(), "AI 服务返回的模型列表无法解析：") {
		t.Errorf("bad JSON: %v", err)
	}

	f.setModels("", http.StatusUnauthorized)
	_, err := f.client("k").Models(ctx)
	var aiErr *Error
	if !errors.As(err, &aiErr) || aiErr.Message != "获取模型列表失败（HTTP 401）" || aiErr.StatusCode != 401 {
		t.Errorf("401: %v", err)
	}
}

func TestReadStreamLineEndings(t *testing.T) {
	text := "data: " + `{"choices":[{"delta":{"content":"a"}}]}` + "\r" +
		"data: " + `{"choices":[{"delta":{"content":"b"}}]}` + "\r\n" +
		"data: " + `{"choices":[{"delta":{"content":"c"}}]}` + "\n" +
		"data: " + `{"choices":[{"delta":{"content":"d"}}]}` // no final newline
	for name, r := range map[string]io.Reader{
		"whole":    strings.NewReader(text),
		"one byte": iotest.OneByteReader(strings.NewReader(text)),
	} {
		var got []string
		err := readStream(r, func(d string) error { got = append(got, d); return nil }, func(err error) error { return err })
		if err != nil || strings.Join(got, "") != "abcd" {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

func TestReadStreamReadError(t *testing.T) {
	broken := io.MultiReader(strings.NewReader(deltaEvent("x")), iotest.ErrReader(errors.New("connection reset")))
	var got []string
	err := readStream(broken, func(d string) error { got = append(got, d); return nil }, func(err error) error {
		return &Error{Message: "wrapped: " + err.Error(), Err: err}
	})
	if err == nil || err.Error() != "wrapped: connection reset" || !reflect.DeepEqual(got, []string{"x"}) {
		t.Errorf("err %v, deltas %q", err, got)
	}
}

func TestStreamReadErrorMessage(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		writeSSE(w, deltaEvent("x"))
		// Abort the connection mid-stream.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	})
	_, err := collect(t, f.client("k"), "m", nil)
	var aiErr *Error
	if !errors.As(err, &aiErr) || !strings.HasPrefix(aiErr.Message, "读取 AI 响应失败：") {
		t.Errorf("err = %v", err)
	}
}

func TestSSEData(t *testing.T) {
	got, err := SSEData(map[string]any{"delta": "<b>&中文\n"})
	if err != nil || string(got) != "data: {\"delta\":\"<b>&中文\\n\"}\n\n" {
		t.Errorf("SSEData = %q, %v", got, err)
	}
	got, err = SSEData(Event{Kind: EventStatus, Message: "a<b"})
	if err != nil || string(got) != `data: {"event":"status","message":"a<b"}`+"\n\n" {
		t.Errorf("SSEData(event) = %q, %v", got, err)
	}
}

func TestStreamTurnParsesToolCallsAndText(t *testing.T) {
	f := newFakeOpenAI(t)
	var rawBody map[string]any
	f.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&rawBody)
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `data: {"choices":[{"delta":{"content":"先查一下。"}}]}`+"\n\n")
		writeSSE(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"search_notes","arguments":"{\"query\":"}}]}}]}`+"\n\n")
		// Second chunk omits index (defaults to 0) and type, and starts index 1 without type.
		writeSSE(w, `data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"\"PPO\"}"}},{"index":1,"id":"call_2","function":{"name":"read_note","arguments":"{\"path\":\"A.md\"}"}}]}}]}`+"\n\n")
		writeSSE(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
		writeSSE(w, "data: [DONE]\n\n")
	})

	tools := []ToolDef{{
		Type: "function",
		Function: ToolFunction{
			Name:        "search_notes",
			Description: "search",
			Parameters:  map[string]any{"type": "object"},
		},
	}}
	msgs := []ToolMessage{textToolMessage(RoleUser, "find PPO")}
	var deltas []string
	res, err := f.client("k").StreamTurn(context.Background(), "m1", msgs, tools, func(d string) error {
		deltas = append(deltas, d)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamTurn error: %v", err)
	}
	if strings.Join(deltas, "") != "先查一下。" || res.Content != "先查一下。" {
		t.Errorf("deltas = %q, content = %q", deltas, res.Content)
	}
	if res.FinishReason != "tool_calls" {
		t.Errorf("FinishReason = %q", res.FinishReason)
	}
	wantCalls := []ToolCall{
		{ID: "call_1", Type: "function", Function: ToolCallFunction{Name: "search_notes", Arguments: `{"query":"PPO"}`}},
		{ID: "call_2", Type: "function", Function: ToolCallFunction{Name: "read_note", Arguments: `{"path":"A.md"}`}},
	}
	if !reflect.DeepEqual(res.ToolCalls, wantCalls) {
		t.Errorf("ToolCalls = %+v, want %+v", res.ToolCalls, wantCalls)
	}
	if rawBody["model"] != "m1" || rawBody["stream"] != true || rawBody["tools"] == nil {
		t.Errorf("request body = %+v", rawBody)
	}
}

func TestStreamSessionHeadersAndCacheKeyFallback(t *testing.T) {
	f := newFakeOpenAI(t)
	var gotHeaders []string
	var gotKeys []string
	f.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotHeaders = append(gotHeaders, r.Header.Get("X-Session-Id"))
		key, _ := body["prompt_cache_key"].(string)
		gotKeys = append(gotKeys, key)
		if key != "" && len(gotKeys) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"Unknown field: prompt_cache_key"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, deltaEvent("ok"))
		writeSSE(w, `data: {"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":900}}}`+"\n\n")
		writeSSE(w, "data: [DONE]\n\n")
	})

	c := f.client("magpie")
	ctx := WithSession(context.Background(), "sess-abc-123")
	res, err := c.StreamTurn(ctx, "m1", []ToolMessage{textToolMessage(RoleUser, "hi")}, nil, nil)
	if err != nil {
		t.Fatalf("StreamTurn error: %v", err)
	}
	if res.Content != "ok" {
		t.Errorf("content = %q", res.Content)
	}
	if res.Usage.PromptTokens != 1000 || res.Usage.CachedTokens != 900 || res.Usage.CompletionTokens != 50 {
		t.Errorf("usage = %+v", res.Usage)
	}
	// First attempt sent prompt_cache_key and fell back; second attempt kept X-Session-Id without prompt_cache_key.
	if !reflect.DeepEqual(gotHeaders, []string{"sess-abc-123", "sess-abc-123"}) {
		t.Errorf("X-Session-Id headers = %q", gotHeaders)
	}
	if !reflect.DeepEqual(gotKeys, []string{"sess-abc-123", ""}) {
		t.Errorf("prompt_cache_key = %q", gotKeys)
	}

	// Subsequent call remembers rejectsCacheKey and omits prompt_cache_key immediately.
	if _, err := c.StreamTurn(ctx, "m1", []ToolMessage{textToolMessage(RoleUser, "hi2")}, nil, nil); err != nil {
		t.Fatalf("second StreamTurn error: %v", err)
	}
	if !reflect.DeepEqual(gotKeys, []string{"sess-abc-123", "", ""}) {
		t.Errorf("after learning, prompt_cache_key = %q", gotKeys)
	}
}

// What a service answers decides whether a request is repeated without
// prompt_cache_key, what is remembered and which error the user sees. Every
// letter is one request: K with the key, T with tools, P with neither, KT both.
func TestStreamCacheKeyRetry(t *testing.T) {
	type reply struct {
		status int
		text   string
	}
	ok := reply{status: 200}
	const generic, tooLong = "Invalid request parameters", "context length exceeded"
	// refusesKey answers bad to requests with the key and rest to the others.
	refusesKey := func(bad, rest reply) func(key, tools bool) reply {
		return func(key, _ bool) reply {
			if key {
				return bad
			}
			return rest
		}
	}
	always := func(r reply) func(key, tools bool) reply { return refusesKey(r, r) }
	noTools := func(_, tools bool) reply {
		if tools {
			return reply{400, "tools are not supported"}
		}
		return ok
	}
	for _, c := range []struct {
		name    string
		service func(key, tools bool) reply
		sent    []string // the requests of two questions
		wantErr string   // of the second question, "" = answered
	}{
		{"accepts all", always(ok), []string{"KT", "KT"}, ""},
		{"refuses the key, 400", refusesKey(reply{400, generic}, ok), []string{"KT T", "T"}, ""},
		{"refuses the key, 422", refusesKey(reply{422, generic}, ok), []string{"KT T", "T"}, ""},
		{"names the key, 500", refusesKey(reply{500, "unknown field Prompt_Cache_Key"}, ok), []string{"KT T", "T"}, ""},
		{"other server error", always(reply{500, "down"}), []string{"KT", "KT"}, "down"},
		{"no tool support", noTools, []string{"KT T K", "KT K"}, ""},
		{"no tool support, refuses the key", func(key, tools bool) reply {
			if key || tools {
				return reply{400, generic}
			}
			return ok
		}, []string{"KT T K P", "T P"}, ""},
		{"always refused", always(reply{400, tooLong}), []string{"KT T K P", "KT T K P"}, tooLong},
		{"always refused, names the key", refusesKey(reply{400, "prompt_cache_key"}, reply{400, tooLong}), []string{"KT T K P", "KT T K P"}, tooLong},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeOpenAI(t)
			var sent []string
			f.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				key, tools := body["prompt_cache_key"] != nil, body["tools"] != nil
				kind := ""
				if key {
					kind = "K"
				}
				if tools {
					kind += "T"
				}
				if kind == "" {
					kind = "P"
				}
				sent = append(sent, kind)
				if a := c.service(key, tools); a.status != 200 {
					w.WriteHeader(a.status)
					fmt.Fprintf(w, `{"error":{"message":%q}}`, a.text)
					return
				}
				writeSSE(w, deltaEvent("ok"))
			})
			v, cl := chatTestVault(t), f.client("magpie")
			for i, want := range c.sent {
				sent = nil
				var answer string
				err := RunChat(context.Background(), cl, v, 20000, ChatRequest{
					Scope: ScopeVault, SessionID: "s", History: []Message{{Role: RoleUser, Content: "hi"}},
				}, func(ev ChatEvent) error { answer += ev.Delta; return nil })
				if got := strings.Join(sent, " "); got != want {
					t.Errorf("question %d sent %q, want %q", i+1, got, want)
				}
				if c.wantErr == "" && (err != nil || answer != "ok") || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
					t.Errorf("question %d: answer %q, error %v, want error %q", i+1, answer, err, c.wantErr)
				}
			}
		})
	}
}

// A failure proves nothing about the key; an answer to a request with it does.
func TestStreamCacheKeyRemembersOnlySuccess(t *testing.T) {
	type step struct {
		upstream  string // what serves the question: "good", "nokey" (refuses the key without naming it)
		tooLong   bool
		sent      string
		wantError bool
	}
	for _, c := range []struct {
		name  string
		steps []step
	}{
		{"refuses the key, first question too long", []step{{"nokey", true, "KT T K P", true}, {"nokey", false, "KT T", false}, {"nokey", false, "T", false}}},
		{"always refused before and after a success", []step{{"good", true, "KT T K P", true}, {"good", false, "KT", false}, {"good", true, "KT K", true}}},
		{"another upstream of the group refuses the key", []step{{"good", false, "KT", false}, {"nokey", false, "KT T", false}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeOpenAI(t)
			var sent []string
			var now step
			f.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				kind := ""
				if body["prompt_cache_key"] != nil {
					kind = "K"
				}
				if body["tools"] != nil {
					kind += "T"
				}
				sent = append(sent, cmp.Or(kind, "P"))
				if now.tooLong || now.upstream == "nokey" && body["prompt_cache_key"] != nil {
					w.WriteHeader(400)
					io.WriteString(w, "Invalid request parameters")
					return
				}
				writeSSE(w, deltaEvent("ok"))
			})
			v, cl := chatTestVault(t), f.client("magpie")
			for i, st := range c.steps {
				now, sent = st, nil
				err := RunChat(context.Background(), cl, v, 20000, ChatRequest{
					Scope: ScopeVault, SessionID: fmt.Sprintf("conversation-%s", st.upstream), History: []Message{{Role: RoleUser, Content: "hi"}},
				}, func(ChatEvent) error { return nil })
				if got := strings.Join(sent, " "); got != st.sent || (err != nil) != st.wantError {
					t.Errorf("question %d sent %q (error %v), want %q", i+1, got, err, st.sent)
				}
			}
		})
	}
}

func TestAcceptedKeysAreBounded(t *testing.T) {
	var a acceptedKeys
	for i := range 3 * maxAcceptedKeys {
		k := acceptedKey{"m", fmt.Sprint(i)}
		a.add(k)
		if !a.has(k) || len(a.set) > maxAcceptedKeys {
			t.Fatalf("after %d entries: %d kept, the last one known: %v", i+1, len(a.set), a.has(k))
		}
	}
}

// A retry that meets a busy or unreachable service must not hide what the
// service said about the request, and a refused key stays refused.
func TestStreamCacheKeyRetryKeepsTheFirstError(t *testing.T) {
	for _, c := range []struct {
		name  string
		retry func(w http.ResponseWriter)
		next  bool // the next request still has the key
	}{
		{"rate limit", func(w http.ResponseWriter) { w.WriteHeader(429); io.WriteString(w, "slow down") }, false},
		{"server error", func(w http.ResponseWriter) { w.WriteHeader(503) }, false},
		{"no connection", func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeOpenAI(t)
			var keys []bool
			f.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body chatRequest
				_ = json.NewDecoder(r.Body).Decode(&body)
				keys = append(keys, body.PromptCacheKey != "")
				switch len(keys) {
				case 1:
					w.WriteHeader(400)
					io.WriteString(w, "context length exceeded")
				case 2:
					c.retry(w)
				default:
					writeSSE(w, deltaEvent("ok"))
				}
			})
			cl, ctx := f.client("magpie"), WithSession(context.Background(), "s")
			_, err := cl.Complete(ctx, "m", nil)
			var aiErr *Error
			if !errors.As(err, &aiErr) || aiErr.StatusCode != 400 || !strings.Contains(aiErr.Message, "context length exceeded") {
				t.Errorf("error = %v, want the first one", err)
			}
			if answer, err := cl.Complete(ctx, "m", nil); answer != "ok" || err != nil {
				t.Errorf("next answer = %q, %v", answer, err)
			}
			if want := []bool{true, false, c.next}; !reflect.DeepEqual(keys, want) {
				t.Errorf("prompt_cache_key sent = %v, want %v", keys, want)
			}
		})
	}
}

func TestStreamCacheKeyRetryCanceled(t *testing.T) {
	f := newFakeOpenAI(t)
	ctx, cancel := context.WithCancel(WithSession(context.Background(), "s"))
	defer cancel()
	requests := 0
	f.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if requests++; requests == 1 {
			w.WriteHeader(400)
			return
		}
		cancel()
		<-r.Context().Done()
	})
	if _, err := f.client("magpie").Complete(ctx, "m", nil); err != context.Canceled || requests != 2 {
		t.Errorf("error = %v after %d requests, want context.Canceled after 2", err, requests)
	}
}

// Errors can also arrive inside a stream that began with status 200.
func TestStreamCacheKeyNamedInsideTheStream(t *testing.T) {
	const refusal = `data: {"error":{"message":"prompt_cache_key is not supported"}}` + "\n\n"
	for _, c := range []struct {
		name, before, want string
		requests           int
	}{
		{"before any text", "", "ok", 2},
		{"after text", deltaEvent("half"), "half", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeOpenAI(t)
			requests := 0
			f.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests++; requests == 1 {
					writeSSE(w, c.before+refusal)
					return
				}
				writeSSE(w, deltaEvent("ok"))
			})
			var got string
			_, err := f.client("magpie").StreamTurn(WithSession(context.Background(), "s"), "m", nil, nil, func(d string) error { got += d; return nil })
			if got != c.want || requests != c.requests || (err != nil) != (c.requests == 1) {
				t.Errorf("text %q after %d requests, error %v", got, requests, err)
			}
		})
	}
}

// Token counts are only logged: an odd usage value must not cost answer text.
func TestStreamKeepsTextWithOddUsage(t *testing.T) {
	for _, usage := range []string{
		`{"prompt_tokens":"12"}`, `{"prompt_tokens":12.5}`, `""`, `[]`, `7`, `null`, `{}`,
		`{"prompt_tokens_details":[]}`, `{"prompt_tokens_details":{"cached_tokens":"3"}}`,
	} {
		f := newFakeOpenAI(t)
		f.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w, `data: {"choices":[{"delta":{"content":"hello"}}],"usage":`+usage+"}\n\n")
		})
		answer, err1 := f.client("").Complete(context.Background(), "m", nil)
		res, err2 := f.client("").StreamTurn(context.Background(), "m", nil, nil, nil)
		if answer != "hello" || res.Content != "hello" || err1 != nil || err2 != nil {
			t.Errorf("usage %s: %q %v, %q %v", usage, answer, err1, res.Content, err2)
		}
	}
}

func TestStreamUsageAnthropicStyle(t *testing.T) {
	f := newFakeOpenAI(t)
	f.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, deltaEvent("hi"))
		writeSSE(w, `data: {"choices":[],"usage":{"input_tokens":100,"cache_read_input_tokens":800,"cache_creation_input_tokens":200,"output_tokens":40}}`+"\n\n")
		writeSSE(w, "data: [DONE]\n\n")
	})

	res, err := f.client("magpie").StreamTurn(context.Background(), "claude", []ToolMessage{textToolMessage(RoleUser, "hi")}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Usage.PromptTokens != 1100 || res.Usage.CachedTokens != 800 || res.Usage.CacheWriteTokens != 200 || res.Usage.CompletionTokens != 40 {
		t.Errorf("usage = %+v", res.Usage)
	}
}

func TestSanitizeSessionID(t *testing.T) {
	if got := sanitizeSessionID("  abc-123_XYZ  "); got != "abc-123_XYZ" {
		t.Errorf("got %q", got)
	}
	if got := sanitizeSessionID("  \t  "); got != "" {
		t.Errorf("blank got %q", got)
	}
	// Non-ASCII, whitespace, control characters or >64 bytes are hashed deterministically.
	a := sanitizeSessionID("中文\r\nInject: 1")
	b := sanitizeSessionID("中文\r\nInject: 1")
	if a != b || !strings.HasPrefix(a, "marginalia-") || len(a) > 64 {
		t.Errorf("sanitized = %q", a)
	}
	long := sanitizeSessionID(strings.Repeat("a", 80))
	if !strings.HasPrefix(long, "marginalia-") || len(long) > 64 {
		t.Errorf("long sanitized = %q", long)
	}
}
