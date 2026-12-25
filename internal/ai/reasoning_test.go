package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// rawService is a fake AI service that records the exact bytes of every
// request. answer gets the number of the request, from 0.
type rawService struct {
	*httptest.Server
	bodies []string
}

func newRawService(t *testing.T, answer func(w http.ResponseWriter, n int, body map[string]any)) *rawService {
	t.Helper()
	s := &rawService{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("request %q: %v", data, err)
		}
		s.bodies = append(s.bodies, string(data))
		answer(w, len(s.bodies)-1, body)
	}))
	t.Cleanup(s.Close)
	return s
}

// client returns a client that has baseURL set but reaches s.
func (s *rawService) client(baseURL string) *Client {
	target, _ := url.Parse(s.URL)
	return NewClient(Options{
		BaseURL: baseURL,
		APIKey:  func() string { return "k" },
		HTTPClient: &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
			return http.DefaultTransport.RoundTrip(r)
		})},
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const (
	deepSeek = "https://api.deepseek.com/v1"
	secret   = "秘密思考"
	readArgs = `{"path":"Knowledge/Cut.md"}`
)

func reasoningEvent(text string) string {
	data, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": nil, "reasoning_content": text}}}})
	return "data: " + string(data) + "\n\n"
}

// askChat asks one question and returns everything the user gets, as JSON.
func askChat(t *testing.T, c *Client, history ...Message) (events string, err error) {
	t.Helper()
	v := chatTestVault(t)
	if _, werr := v.WriteNote("Knowledge/Cut.md", "# 标题\n正文\n", nil); werr != nil {
		t.Fatal(werr)
	}
	history = append(history, Message{Role: RoleUser, Content: "改写"})
	err = RunChat(context.Background(), c, v, 20000, ChatRequest{Model: "m", History: history, Scope: ScopeVault, SessionID: "s"},
		func(ev ChatEvent) error {
			data, err := json.Marshal(ev)
			events += string(data) + "\n"
			return err
		})
	return events, err
}

// reasoningOf returns the reasoning_content of each assistant message with tool
// calls in a request; "-" stands for a missing field.
func reasoningOf(t *testing.T, body string) string {
	t.Helper()
	var req struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range req.Messages {
		r, ok := m["reasoning_content"]
		switch {
		case ok && m["tool_calls"] == nil:
			t.Errorf("reasoning in a %v message without tool calls", m["role"])
		case ok:
			out = append(out, fmt.Sprint(r))
		case m["tool_calls"] != nil:
			out = append(out, "-")
		}
	}
	return strings.Join(out, "|")
}

// DeepSeek refuses a request with tools that lacks the reasoning of an earlier
// tool round. It gets all of it back, unchanged, and nobody else sees it.
func TestDeepSeekGetsReasoningBack(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)

	s := newRawService(t, func(w http.ResponseWriter, n int, body map[string]any) {
		calls := 0
		for _, m := range body["messages"].([]any) {
			m := m.(map[string]any)
			if m["tool_calls"] == nil {
				continue
			}
			calls++
			if _, ok := m["reasoning_content"]; !ok {
				w.WriteHeader(400)
				io.WriteString(w, "The reasoning_content in the thinking mode must be passed back to the API.")
				return
			}
		}
		switch calls {
		case 0:
			writeSSE(w, reasoningEvent(secret)+reasoningEvent(" 一\n")+deltaEvent("先看看。")+toolEvent("read_note", readArgs)+finishEvent("tool_calls")+doneEvent)
		case 1: // reasoning that is there but empty
			writeSSE(w, reasoningEvent("")+toolEvent("edit_note", `{"path":"Knowledge/Cut.md","old_text":"正文","new_text":"新正文"}`)+finishEvent("tool_calls")+doneEvent)
		case 2: // cut off
			writeSSE(w, reasoningEvent(secret+"三")+toolEvent("read_note", readArgs)+finishEvent("length")+doneEvent)
		default:
			writeSSE(w, reasoningEvent(secret+"四")+deltaEvent("改好了。")+
				`data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`+"\n\n"+doneEvent)
		}
	})
	events, err := askChat(t, s.client(deepSeek))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"", secret + " 一\n", secret + " 一\n|", secret + " 一\n||" + secret + "三"}
	if len(s.bodies) != len(want) {
		t.Fatalf("%d requests, want %d", len(s.bodies), len(want))
	}
	for i, body := range s.bodies {
		if got := reasoningOf(t, body); got != want[i] {
			t.Errorf("request %d has the reasoning %q, want %q", i, got, want[i])
		}
	}
	if !strings.Contains(events, "改好了。") || !strings.Contains(events, "新正文") {
		t.Errorf("events: %s", events)
	}
	if strings.Contains(events, secret) || strings.Contains(events, "reasoning") {
		t.Errorf("the user sees the reasoning: %s", events)
	}
	if !strings.Contains(log.String(), "ai: usage") || strings.Contains(log.String(), secret) {
		t.Errorf("log: %s", log.String())
	}
}

// Without thinking DeepSeek sends no reasoning, or null, and gets none back.
func TestDeepSeekWithoutThinking(t *testing.T) {
	for _, null := range []string{"", `data: {"choices":[{"delta":{"content":"","reasoning_content":null}}]}` + "\n\n"} {
		s := newRawService(t, func(w http.ResponseWriter, n int, _ map[string]any) {
			if n == 0 {
				writeSSE(w, null+toolEvent("read_note", readArgs)+doneEvent)
				return
			}
			writeSSE(w, deltaEvent("好")+doneEvent)
		})
		if _, err := askChat(t, s.client(deepSeek)); err != nil || len(s.bodies) != 2 || strings.Contains(s.bodies[1], "reasoning_content") {
			t.Errorf("%d requests, %v", len(s.bodies), err)
		}
	}
}

// The closing request at the round limit has no tools, but it still carries the
// reasoning: DeepSeek's published converter refuses it otherwise, and its guide
// says that reasoning it does not need is ignored. A service that refuses it
// there is asked once more without it.
func TestDeepSeekClosingRequest(t *testing.T) {
	for _, c := range []struct {
		name     string
		refused  bool // whether the closing request is refused with or without reasoning
		requests int
	}{
		{"without reasoning", false, maxChatToolRounds + 1},
		{"with reasoning", true, maxChatToolRounds + 2},
	} {
		t.Run("refused "+c.name, func(t *testing.T) {
			var s *rawService
			s = newRawService(t, func(w http.ResponseWriter, n int, body map[string]any) {
				switch {
				case body["tools"] != nil:
					writeSSE(w, reasoningEvent(secret)+toolEvent("read_note", readArgs)+doneEvent)
				case strings.Contains(s.bodies[n], "reasoning_content") == c.refused:
					w.WriteHeader(400)
					io.WriteString(w, "reasoning_content")
				default:
					writeSSE(w, deltaEvent("总结")+doneEvent)
				}
			})
			events, err := askChat(t, s.client(deepSeek))
			if err != nil || !strings.Contains(events, "总结") || len(s.bodies) != c.requests {
				t.Fatalf("%d requests, %v, events %s", len(s.bodies), err, events)
			}
			if got := strings.Count(s.bodies[maxChatToolRounds], secret); got != maxChatToolRounds {
				t.Errorf("the closing request has the reasoning of %d rounds", got)
			}
		})
	}
}

// A service that sends reasoning but refuses to get it back is asked once more
// without it, and not sent any again: the answer is the one it gives today.
func TestReasoningRefused(t *testing.T) {
	for _, status := range []int{400, 422} {
		s := newRawService(t, func(w http.ResponseWriter, n int, _ map[string]any) {
			body := `reasoning_content`
			switch {
			case n == 1:
				w.WriteHeader(status)
				io.WriteString(w, "Unknown field "+body)
			case n < 4:
				writeSSE(w, reasoningEvent(secret)+toolEvent("read_note", readArgs)+doneEvent)
			default:
				writeSSE(w, deltaEvent("读完了")+doneEvent)
			}
		})
		events, err := askChat(t, s.client(deepSeek))
		if err != nil || !strings.Contains(events, "读完了") || len(s.bodies) != 5 {
			t.Fatalf("%d: %d requests, %v, events %s", status, len(s.bodies), err, events)
		}
		for i, body := range s.bodies {
			if strings.Contains(body, "reasoning_content") != (i == 1) {
				t.Errorf("%d: request %d has the reasoning %q", status, i, reasoningOf(t, body))
			}
		}
		want := strings.Replace(s.bodies[1], `,"reasoning_content":"`+secret+`"`, "", 1)
		if s.bodies[2] != want {
			t.Errorf("%d: the second try differs in more than the reasoning", status)
		}
	}
}

// When both tries are refused, the user sees the reason, not the complaint
// about the field that was added or left out.
func TestReasoningRefusedTwice(t *testing.T) {
	for _, c := range []struct{ with, without, want string }{
		{"context too long", "reasoning_content must be passed back", "context too long"},
		{"unknown field reasoning_content", "context too long", "context too long"},
		{"bad with", "bad without", "bad without"},
	} {
		s := newRawService(t, func(w http.ResponseWriter, n int, body map[string]any) {
			if n == 0 {
				writeSSE(w, reasoningEvent(secret)+toolEvent("read_note", readArgs)+doneEvent)
				return
			}
			w.WriteHeader(400)
			io.WriteString(w, []string{"", c.with, c.without}[n])
		})
		_, err := askChat(t, s.client(deepSeek))
		if err == nil || !strings.Contains(err.Error(), c.want) || len(s.bodies) != 3 {
			t.Errorf("%d requests, err %v, want %q", len(s.bodies), err, c.want)
		}
	}
}

// A busy or unreachable service says nothing about the request, so the first
// error stays. An answer that began and broke off is reported as such.
func TestReasoningRetryKeepsTheReason(t *testing.T) {
	status := func(code int) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { w.WriteHeader(code); io.WriteString(w, "busy") }
	}
	for _, c := range []struct {
		name  string
		retry func(w http.ResponseWriter)
		want  string
	}{
		{"401", status(401), "context too long"},
		{"429", status(429), "context too long"},
		{"503", status(503), "context too long"},
		{"no response", hangUp, "context too long"},
		{"error in the stream", func(w http.ResponseWriter) { writeSSE(w, errorEvent) }, "upstream died"},
		{"broken before any text", func(w http.ResponseWriter) { writeSSE(w, reasoningEvent("x")); hangUp(w) }, "读取 AI 响应失败"},
		{"broken after some text", func(w http.ResponseWriter) { writeSSE(w, deltaEvent("半")); hangUp(w) }, "读取 AI 响应失败"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newRawService(t, func(w http.ResponseWriter, n int, _ map[string]any) {
				switch n {
				case 0:
					writeSSE(w, reasoningEvent(secret)+toolEvent("read_note", readArgs)+doneEvent)
				case 1:
					w.WriteHeader(400)
					io.WriteString(w, "context too long")
				default:
					c.retry(w)
				}
			})
			_, err := askChat(t, s.client(deepSeek))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%d requests, err %v, want %q", len(s.bodies), err, c.want)
			}
		})
	}
}

func TestReasoningRetryCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newRawService(t, func(w http.ResponseWriter, n int, _ map[string]any) {
		switch n {
		case 0:
			writeSSE(w, reasoningEvent(secret)+toolEvent("read_note", readArgs)+doneEvent)
		case 1:
			w.WriteHeader(400)
		default:
			cancel()
			time.Sleep(20 * time.Millisecond)
		}
	})
	err := RunChat(ctx, s.client(deepSeek), chatTestVault(t), 20000,
		ChatRequest{Model: "m", History: []Message{{Role: RoleUser, Content: "x"}}, Scope: ScopeVault}, func(ChatEvent) error { return nil })
	if err != context.Canceled {
		t.Errorf("err = %v", err)
	}
}

// The guide says that requests with tools need the reasoning of earlier
// questions too, which the app does not keep. Others have measured that the
// service accepts such requests, with tools. This covers the documented rule,
// not observed behaviour: if the service did refuse, the question would still
// be answered, without tools.
func TestDeepSeekLaterQuestion(t *testing.T) {
	s := newRawService(t, func(w http.ResponseWriter, _ int, body map[string]any) {
		if body["tools"] != nil {
			w.WriteHeader(400)
			io.WriteString(w, "reasoning_content must be passed back")
			return
		}
		writeSSE(w, reasoningEvent(secret)+deltaEvent("直接回答")+doneEvent)
	})
	events, err := askChat(t, s.client(deepSeek), Message{Role: RoleUser, Content: "先前"}, Message{Role: RoleAssistant, Content: "答"})
	if err != nil || !strings.Contains(events, "直接回答") || strings.Contains(strings.Join(s.bodies, ""), `"reasoning_content"`) {
		t.Errorf("err %v, events %s", err, events)
	}
}

func TestWantsReasoning(t *testing.T) {
	for base, want := range map[string]bool{
		"https://api.deepseek.com": true, "https://API.DeepSeek.com/v1/": true, "https://api.deepseek.com:443/beta": true,
		"http://127.0.0.1:3425/v1": false, "https://openrouter.ai/api/v1": false, "https://api.openai.com/v1": false,
		"https://api.deepseek.com.example.org/v1": false, "https://example.org/api.deepseek.com": false, "": false, "::": false,
	} {
		if got := NewClient(Options{BaseURL: base}).wantsReasoning; got != want {
			t.Errorf("%q: %v", base, got)
		}
	}
}

// oldToolMessage and oldToolRequest are the request as it was before
// reasoning_content was added.
type oldToolMessage struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}
type oldToolRequest struct {
	Model    string           `json:"model"`
	Messages []oldToolMessage `json:"messages"`
	Tools    []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description,omitempty"`
			Parameters  json.RawMessage `json:"parameters,omitempty"`
		} `json:"function"`
	} `json:"tools,omitempty"`
	Stream         bool   `json:"stream"`
	PromptCacheKey string `json:"prompt_cache_key,omitempty"`
}

// Every other service gets the same bytes as before, whether or not it sends
// reasoning, and so does DeepSeek when it sends none.
func TestOtherRequestsAreUnchanged(t *testing.T) {
	read := toolEvent("read_note", readArgs)
	answer := deltaEvent("好") + doneEvent
	refuse := func(w http.ResponseWriter, why string) { w.WriteHeader(400); io.WriteString(w, why) }
	for _, c := range []struct {
		name     string
		requests int
		answer   func(w http.ResponseWriter, n int, body map[string]any, think string)
	}{
		{"tool rounds", 3, func(w http.ResponseWriter, n int, _ map[string]any, think string) {
			if n < 2 {
				writeSSE(w, think+deltaEvent("看")+read+finishEvent("tool_calls")+doneEvent)
				return
			}
			writeSSE(w, think+answer)
		}},
		{"prompt_cache_key refused", 3, func(w http.ResponseWriter, n int, body map[string]any, think string) {
			switch {
			case body["prompt_cache_key"] != nil:
				refuse(w, "unknown field prompt_cache_key")
			case n == 1:
				writeSSE(w, think+read+doneEvent)
			default:
				writeSSE(w, think+answer)
			}
		}},
		{"prompt_cache_key refused after a tool round", 3, func(w http.ResponseWriter, n int, _ map[string]any, think string) {
			switch n {
			case 0:
				writeSSE(w, think+read+doneEvent)
			case 1:
				refuse(w, "unknown field prompt_cache_key")
			default:
				writeSSE(w, think+answer)
			}
		}},
		{"tools refused", 3, func(w http.ResponseWriter, _ int, body map[string]any, think string) {
			if body["tools"] != nil {
				refuse(w, "no tools")
				return
			}
			writeSSE(w, think+answer)
		}},
		{"round limit", maxChatToolRounds + 1, func(w http.ResponseWriter, _ int, body map[string]any, think string) {
			if body["tools"] != nil {
				writeSSE(w, think+read+doneEvent)
				return
			}
			writeSSE(w, think+answer)
		}},
		{"cut-off turn", 2, func(w http.ResponseWriter, n int, _ map[string]any, think string) {
			if n == 0 {
				writeSSE(w, think+toolEvent("read_note", readArgs, "write_note", `{"path":"Knowledge/N.md","content":"写到`)+finishEvent("length")+doneEvent)
				return
			}
			writeSSE(w, think+answer)
		}},
		{"error after a tool round", 2, func(w http.ResponseWriter, n int, _ map[string]any, think string) {
			if n == 0 {
				writeSSE(w, think+read+doneEvent)
				return
			}
			refuse(w, "context too long")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := func(base, think string) []string {
				s := newRawService(t, func(w http.ResponseWriter, n int, body map[string]any) { c.answer(w, n, body, think) })
				_, _ = askChat(t, s.client(base))
				return s.bodies
			}
			const other = "https://ai.example.org/v1"
			plain := run(other, "")
			if len(plain) != c.requests {
				t.Fatalf("%d requests, want %d", len(plain), c.requests)
			}
			for i, body := range plain {
				var old oldToolRequest
				dec := json.NewDecoder(strings.NewReader(body))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&old); err != nil {
					t.Errorf("request %d: %v", i, err)
				}
				if data, _ := json.Marshal(old); string(data) != body {
					t.Errorf("request %d is not what it was:\n%s\n%s", i, body, data)
				}
			}
			for name, got := range map[string][]string{
				"with reasoning":             run(other, reasoningEvent(secret)),
				"DeepSeek without reasoning": run(deepSeek, ""),
			} {
				if strings.Join(got, "\n") != strings.Join(plain, "\n") {
					t.Errorf("%s: the requests differ", name)
				}
			}
		})
	}
}
