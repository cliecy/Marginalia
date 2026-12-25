package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func finishEvent(reason string) string {
	return `data: {"choices":[{"delta":{},"finish_reason":"` + reason + `"}]}` + "\n\n"
}

const doneEvent = "data: [DONE]\n\n"

// hangUp breaks the connection in the middle of the answer.
func hangUp(w http.ResponseWriter) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		conn.Close()
	}
}

// writeServer plans e2ePlan, writes Knowledge/b.md with write, and every other
// note in full.
func writeServer(t *testing.T, write func(w http.ResponseWriter)) *fakeOpenAI {
	t.Helper()
	f := newFakeOpenAI(t)
	f.setChat(func(w http.ResponseWriter, _ *http.Request, body chatRequest) {
		prompt := body.Messages[1].Content
		switch {
		case strings.Contains(prompt, PlanPrompt):
			writeSSE(w, deltaEvent(e2ePlan)+finishEvent("stop")+doneEvent)
		case strings.Contains(prompt, "## 你要写的笔记：Knowledge/b.md\n"):
			write(w)
		default:
			writeSSE(w, deltaEvent("# 新主题\n")+finishEvent("stop")+doneEvent)
		}
	})
	return f
}

// An empty or cut-off answer never becomes the new text of a note, and the
// other operations go on. A service that leaves out finish_reason or [DONE]
// still has its answers used.
func TestAgentSkipsIncompleteAnswers(t *testing.T) {
	send := func(events ...string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { writeSSE(w, strings.Join(events, "")) }
	}
	text := deltaEvent("# B\n新的内容")
	const cut, empty = "没有写完", "没有收到 AI 写的内容"
	for _, c := range []struct {
		name  string
		write func(http.ResponseWriter)
		skip  string // "" when the answer is to be used
	}{
		{"no text", send(finishEvent("stop"), doneEvent), empty},
		{"blank text", send(deltaEvent(" \n\n"), finishEvent("stop"), doneEvent), empty},
		{"empty fence", send(deltaEvent("```markdown\n```"), finishEvent("stop"), doneEvent), empty},
		{"blank line in a fence", send(deltaEvent("```md\n\n```"), doneEvent), empty},
		{"only an opening fence", send(deltaEvent("```markdown\n")), empty},
		{"length", send(text, finishEvent("length"), doneEvent), cut},
		{"length in the last text chunk", send(`data: {"choices":[{"delta":{"content":"# B"},"finish_reason":"length"}]}`+"\n\n", doneEvent), cut},
		{"length without text", send(finishEvent("length"), doneEvent), cut},
		{"model_length", send(text, finishEvent("model_length"), doneEvent), cut},
		{"MAX_TOKENS", send(text, finishEvent("MAX_TOKENS"), doneEvent), cut},
		{"content_filter", send(text, finishEvent("content_filter"), doneEvent), cut},
		{"insufficient_system_resource", send(text, finishEvent("insufficient_system_resource"), doneEvent), cut},
		{"broken connection", func(w http.ResponseWriter) { writeSSE(w, text); hangUp(w) }, cut},

		{"stop and [DONE]", send(text, finishEvent("stop"), doneEvent), ""},
		{"no finish_reason", send(text, doneEvent), ""},
		{"no [DONE]", send(text, finishEvent("stop")), ""},
		{"neither", send(text), ""},
		{"null finish_reason", send(text, `data: {"choices":[{"delta":{},"finish_reason":null}]}`+"\n\n", doneEvent), ""},
		{"unknown finish_reason", send(text, finishEvent("eos_token"), doneEvent), ""},
		{"odd finish_reason", send(`data: {"choices":[{"delta":{"content":"# B\n新的内容"},"finish_reason":0}]}`+"\n\n", doneEvent), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			payloads, err := runAgent(t, writeServer(t, c.write).client("k"), agentVault(t), AgentRequest{Task: "x"})
			if err != nil {
				t.Fatal(err)
			}
			written := map[string]string{}
			var ops, skipped []string
			var why string
			for _, p := range payloads {
				var e struct {
					Event, Message, Skipped string
					Proposal                *Proposal
				}
				if err := json.Unmarshal([]byte(p), &e); err != nil {
					t.Fatal(err)
				}
				if e.Proposal != nil {
					ops = append(ops, e.Proposal.Op)
					written[e.Proposal.Path] = e.Proposal.After
				}
				if e.Skipped != "" {
					skipped = append(skipped, e.Skipped)
					why = e.Message
				}
			}
			wantOps := "create,move,delete"
			if c.skip == "" {
				wantOps = "update," + wantOps
				if written["Knowledge/b.md"] != "# B\n新的内容\n" || len(skipped) != 0 {
					t.Errorf("a whole answer became %q, skipped %q", written["Knowledge/b.md"], skipped)
				}
			} else if strings.Join(skipped, ",") != "Knowledge/b.md" || !strings.HasPrefix(why, "（1/4）Knowledge/b.md ") || !strings.Contains(why, c.skip) {
				t.Errorf("skipped %q with %q", skipped, why)
			}
			if got := strings.Join(ops, ","); got != wantOps {
				t.Errorf("proposals %s, want %s", got, wantOps)
			}
			if written["Knowledge/new.md"] != "# 新主题\n" {
				t.Errorf("the next note became %q", written["Knowledge/new.md"])
			}
			if !strings.Contains(payloads[len(payloads)-1], `"event":"done"`) {
				t.Errorf("last event %s", payloads[len(payloads)-1])
			}
		})
	}
}

// A cut-off plan ends the run with the reason, even when it happens to parse.
func TestAgentCutOffPlan(t *testing.T) {
	f := newFakeOpenAI(t)
	f.setChat(func(w http.ResponseWriter, _ *http.Request, _ chatRequest) {
		writeSSE(w, deltaEvent(e2ePlan)+finishEvent("length")+doneEvent)
	})
	payloads, err := runAgent(t, f.client("k"), agentVault(t), AgentRequest{Task: "x"})
	if !errors.Is(err, ErrCutOff) || !strings.Contains(err.Error(), "没有写完") || len(payloads) != 1 {
		t.Errorf("err %v after %q", err, payloads)
	}
}

// chatRun answers each chat turn with one of turns and returns the proposals
// and what the last request says about the tool calls.
func chatRun(t *testing.T, turns ...string) (proposals []*Proposal, results string, err error) {
	t.Helper()
	f := newFakeOpenAI(t)
	n := 0
	f.setChat(func(w http.ResponseWriter, _ *http.Request, body chatRequest) {
		results = ""
		for _, m := range body.Messages {
			if m.Role == RoleTool {
				results += m.Content + "\n"
			}
		}
		turn := turns[min(n, len(turns)-1)]
		n++
		writeSSE(w, strings.TrimSuffix(turn, "<break>"))
		if strings.HasSuffix(turn, "<break>") {
			hangUp(w)
		}
	})
	v := chatTestVault(t)
	if _, werr := v.WriteNote("Knowledge/Cut.md", "# 标题\n正文\n", nil); werr != nil {
		t.Fatal(werr)
	}
	err = RunChat(context.Background(), f.client("k"), v, 20000, ChatRequest{
		History: []Message{{Role: RoleUser, Content: "改写"}},
		Scope:   ScopeVault,
	}, func(ev ChatEvent) error {
		if ev.Proposal != nil {
			proposals = append(proposals, ev.Proposal)
		}
		return nil
	})
	return proposals, results, err
}

func toolEvent(name, args string) string {
	data, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{
		"tool_calls": []any{map[string]any{"index": 0, "id": "c1", "type": "function", "function": map[string]any{"name": name, "arguments": args}}},
	}}}})
	return "data: " + string(data) + "\n\n"
}

// The chat's tools do not propose empty or cut-off text either, and tell the
// model why.
func TestChatRefusesIncompleteChanges(t *testing.T) {
	const (
		write = `{"path":"Knowledge/Cut.md","content":"# 标题\n写到一"}`
		edit  = `{"path":"Knowledge/Cut.md","old_text":"正文","new_text":"写到一"}`
		move  = `{"path":"Knowledge/Cut.md","to":"Knowledge/Cu"}`
		del   = `{"path":"Knowledge/Cut.md"}`
	)
	answer := deltaEvent("好") + doneEvent
	for _, c := range []struct {
		name, tool, args, finish string
		want                     string // in the tool result; "" when the change is to be proposed
	}{
		{"write, length", "write_note", write, "length", "没有写完"},
		{"write, max_tokens", "write_note", write, "max_tokens", "没有写完"},
		{"edit, length", "edit_note", edit, "length", "没有写完"},
		{"move, length", "move_note", move, "length", "没有写完"},
		{"delete, length", "delete_note", del, "length", "没有写完"},
		{"write, cut arguments", "write_note", write[:len(write)-4], "", "参数 JSON 无效"},
		{"write, empty", "write_note", `{"path":"Knowledge/Cut.md","content":""}`, "tool_calls", "content 不能为空"},
		{"write, empty fence", "write_note", `{"path":"Knowledge/Cut.md","content":"` + "```markdown\\n\\n```" + `"}`, "tool_calls", "content 不能为空"},
		{"edit to blank", "edit_note", `{"path":"Knowledge/Cut.md","old_text":"# 标题\n正文\n","new_text":""}`, "tool_calls", "变成空白"},

		{"write", "write_note", write, "tool_calls", ""},
		{"write, no finish_reason", "write_note", write, "", ""},
		{"edit, stop", "edit_note", edit, "stop", ""},
		{"edit that deletes a line", "edit_note", `{"path":"Knowledge/Cut.md","old_text":"正文\n","new_text":""}`, "tool_calls", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			turn := toolEvent(c.tool, c.args)
			if c.finish != "" {
				turn += finishEvent(c.finish)
			}
			proposals, results, err := chatRun(t, turn+doneEvent, answer)
			if err != nil {
				t.Fatal(err)
			}
			if c.want == "" {
				if len(proposals) != 1 {
					t.Errorf("%d proposals, want 1; result %q", len(proposals), results)
				}
				return
			}
			if len(proposals) != 0 || !strings.Contains(results, c.want) {
				t.Errorf("%d proposals, result %q", len(proposals), results)
			}
		})
	}

	t.Run("reading goes on", func(t *testing.T) {
		_, results, err := chatRun(t, toolEvent("read_note", del)+finishEvent("length")+doneEvent, answer)
		if err != nil || !strings.Contains(results, "正文") {
			t.Errorf("result %q, %v", results, err)
		}
	})
	t.Run("retried", func(t *testing.T) {
		proposals, _, err := chatRun(t, toolEvent("write_note", write)+finishEvent("length")+doneEvent,
			toolEvent("write_note", `{"path":"Knowledge/Cut.md","content":"# 标题\n写到最后"}`)+finishEvent("tool_calls")+doneEvent, answer)
		if err != nil || len(proposals) != 1 || proposals[0].After != "# 标题\n写到最后\n" {
			t.Errorf("proposals %v, %v", proposals, err)
		}
	})
	t.Run("broken connection", func(t *testing.T) {
		proposals, _, err := chatRun(t, toolEvent("write_note", write)+"<break>")
		if err == nil || len(proposals) != 0 {
			t.Errorf("%d proposals, %v", len(proposals), err)
		}
	})
}
