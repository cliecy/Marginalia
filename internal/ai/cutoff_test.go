package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"marginalia/internal/vault"
)

func finishEvent(reason string) string {
	return `data: {"choices":[{"delta":{},"finish_reason":"` + reason + `"}]}` + "\n\n"
}

const (
	doneEvent  = "data: [DONE]\n\n"
	errorEvent = `data: {"error":{"message":"upstream died"}}` + "\n\n"
)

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
		{"sensitive", send(text, finishEvent("sensitive"), doneEvent), cut},
		{"network_error", send(text, finishEvent("network_error"), doneEvent), cut},
		{"model_context_window_exceeded", send(text, finishEvent("model_context_window_exceeded"), doneEvent), cut},
		{"content_filter with a detail", send(text, finishEvent("content_filter: RECITATION"), doneEvent), cut},
		{"error event after text", send(text, errorEvent), "upstream died"},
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

// An error the service reports before any text is not about this note: it still
// ends the run.
func TestAgentErrorEventBeforeText(t *testing.T) {
	f := writeServer(t, func(w http.ResponseWriter) { writeSSE(w, errorEvent) })
	payloads, err := runAgent(t, f.client("k"), agentVault(t), AgentRequest{Task: "x"})
	if err == nil || err.Error() != "AI 返回错误：upstream died" || strings.Contains(strings.Join(payloads, ""), "skipped") {
		t.Errorf("err %v after %q", err, payloads)
	}
}

// The requests after a skipped note say that it was not written, so that its
// text stays where it is. Without a skip they do not mention it.
func TestAgentTellsWriterWhatWasSkipped(t *testing.T) {
	const notice = "Knowledge/b.md 没有写成"
	for _, c := range []struct {
		name, answer string
		want         bool
	}{
		{"skipped", deltaEvent("# B\n半") + finishEvent("length"), true},
		{"written", deltaEvent("# B\n全文") + finishEvent("stop"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var next string
			f := newFakeOpenAI(t)
			f.setChat(func(w http.ResponseWriter, _ *http.Request, body chatRequest) {
				prompt := body.Messages[1].Content
				switch {
				case strings.Contains(prompt, PlanPrompt):
					writeSSE(w, deltaEvent(e2ePlan)+doneEvent)
				case strings.Contains(prompt, "## 你要写的笔记：Knowledge/b.md\n"):
					writeSSE(w, c.answer+doneEvent)
				default:
					next = prompt
					writeSSE(w, deltaEvent("# 新主题")+doneEvent)
				}
			})
			if _, err := runAgent(t, f.client("k"), agentVault(t), AgentRequest{Task: "x"}); err != nil {
				t.Fatal(err)
			}
			if next == "" || strings.Contains(next, notice) != c.want || strings.Contains(next, "必须留在原处") != c.want {
				t.Errorf("the next request ends with %q", next[max(0, len(next)-600):])
			}
		})
	}
}

func TestBlankNote(t *testing.T) {
	for _, s := range []string{
		"", " \n", "\ufeff", "\u200b\n", "\ufeff```markdown\n\u200b\n```",
		"```", "```\n```", "``````", "```markdown```", "```markdown\n", "```Markdown\n```", "``` markdown\n```",
		"```text\n\n```", "````markdown\n\n````", "~~~markdown\n\n~~~", "~~~", "```md\r\n\r\n```",
	} {
		if !blankNote(s) {
			t.Errorf("%q has text", s)
		}
	}
	for _, s := range []string{
		"x", "# 标题", "---\ntype: note\n---",
		"```go\nfmt.Println()\n```", "```mermaid\ngraph TD\n```", "~~~text\nx\n~~~", "````\nx\n````",
		"```markdown\n# 标题\n```", "```markdown\n# 标题", "```x```", "```\n```\n正文",
	} {
		if blankNote(s) {
			t.Errorf("%q is taken for blank", s)
		}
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

// toolEvent calls tools, given as name, arguments, name, arguments, …
func toolEvent(callsAndArgs ...string) string {
	var calls []any
	for i := 0; i < len(callsAndArgs); i += 2 {
		calls = append(calls, map[string]any{"index": i / 2, "id": fmt.Sprintf("c%d", i/2+1), "type": "function",
			"function": map[string]any{"name": callsAndArgs[i], "arguments": callsAndArgs[i+1]}})
	}
	data, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": calls}}}})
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

// Calls are written in order, so only the last call of a cut-off turn can be
// incomplete. The ones before it count, except a deletion: what it relies on may
// be in the call that was lost.
func TestChatCutOffTurnKeepsWholeCalls(t *testing.T) {
	const (
		edit  = `{"path":"Knowledge/Cut.md","old_text":"正文","new_text":"新正文"}`
		write = `{"path":"Knowledge/N1.md","content":"# N1"}`
		move  = `{"path":"Knowledge/Cut.md","to":"Knowledge/Moved.md"}`
		del   = `{"path":"Knowledge/Cut.md"}`
		cut   = `{"path":"Knowledge/N2.md","content":"# N2 写到`
	)
	for _, c := range []struct {
		name  string
		calls []string
		want  string
	}{
		{"edit, write, cut write", []string{"edit_note", edit, "write_note", write, "write_note", cut}, "update Knowledge/Cut.md,create Knowledge/N1.md"},
		{"move, cut write", []string{"move_note", move, "write_note", cut}, "move Knowledge/Cut.md"},
		{"repaired last call", []string{"write_note", write, "write_note", cut + `"}`}, "create Knowledge/N1.md"},
		{"delete, cut write", []string{"delete_note", del, "write_note", cut}, ""},
		{"delete, write, read", []string{"delete_note", del, "write_note", write, "read_note", `{"path":"Knowledge/N1.md"}`}, "create Knowledge/N1.md"},
	} {
		t.Run(c.name, func(t *testing.T) {
			proposals, results, err := chatRun(t, toolEvent(c.calls...)+finishEvent("length")+doneEvent, deltaEvent("好")+doneEvent)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, p := range proposals {
				got = append(got, p.Op+" "+p.Path)
			}
			if strings.Join(got, ",") != c.want {
				t.Errorf("proposals %q, want %s", got, c.want)
			}
			if c.calls[len(c.calls)-2] == "write_note" && !strings.Contains(results, "一次只改一篇笔记") {
				t.Errorf("the model is not told to send fewer calls: %q", results)
			}
			if strings.Contains(results, "先写一部分") && !strings.Contains(results, "已有的笔记请用 edit_note 一节一节地改") {
				t.Errorf("the model is told to write part of an existing note: %q", results)
			}
			if c.calls[0] == "delete_note" && !strings.Contains(results, "没有执行删除") {
				t.Errorf("the model is not told why the deletion was refused: %q", results)
			}
		})
	}
}

// runPlan runs a plan, answering every writing request with a short note, and
// returns the events and the writing requests.
func runPlan(t *testing.T, v *vault.Vault, ops ...map[string]any) (events []Event, prompts []string) {
	t.Helper()
	plan, _ := json.Marshal(map[string]any{"summary": "s", "operations": ops})
	f := newFakeOpenAI(t)
	f.setChat(func(w http.ResponseWriter, _ *http.Request, body chatRequest) {
		prompt := body.Messages[1].Content
		if strings.Contains(prompt, PlanPrompt) {
			writeSSE(w, deltaEvent(string(plan))+doneEvent)
			return
		}
		prompts = append(prompts, prompt)
		writeSSE(w, deltaEvent("# 新")+doneEvent)
	})
	err := RunAgent(context.Background(), f.client("k"), v, 200000, AgentRequest{Task: "x"},
		func(e Event) error { events = append(events, e); return nil })
	if err != nil {
		t.Fatal(err)
	}
	return events, prompts
}

func planOp(op, path string) map[string]any { return map[string]any{"op": op, "path": path} }

// written lists the proposals and skipped the notes named in Skipped.
func outcomeOf(events []Event) (written, skipped string) {
	var w, s []string
	for _, e := range events {
		if e.Proposal != nil {
			w = append(w, e.Proposal.Op+" "+e.Proposal.Path)
		}
		if e.Skipped != "" {
			s = append(s, e.Skipped)
		}
	}
	return strings.Join(w, ","), strings.Join(s, ",")
}

// A knowledge map that is too long is skipped in every run. No text is meant
// for it, so it does not count as a missing note.
func TestAgentLongIndexIsNotAMissingNote(t *testing.T) {
	v := agentVault(t)
	long := strings.Repeat("长", focusNoteLimit+1)
	for _, p := range []string{"index.md", "Knowledge/b.md"} {
		if _, err := v.WriteNote(p, long, nil); err != nil {
			t.Fatal(err)
		}
	}
	events, prompts := runPlan(t, v, planOp("update", "index.md"), planOp("create", "Knowledge/new.md"))
	if w, s := outcomeOf(events); w != "create Knowledge/new.md" || s != "" {
		t.Errorf("proposals %q, skipped %q", w, s)
	}
	if want := "（1/2）index.md 太长，AI 看不到全文，已跳过，请手动修改"; events[2].Message != want {
		t.Errorf("status %q, want %q", events[2].Message, want)
	}
	if strings.Contains(prompts[0], "没有写成") {
		t.Error("the writer is told about the knowledge map")
	}
	events, _ = runPlan(t, v, planOp("update", "Knowledge/b.md"))
	if _, s := outcomeOf(events); s != "Knowledge/b.md" {
		t.Errorf("skipped %q", s)
	}
}

// A planned note that the app cannot write is reported before anything is
// written, so that the text meant for it stays where it is.
func TestAgentReportsPlannedNotesItCannotWrite(t *testing.T) {
	for _, c := range []struct {
		name         string
		op           map[string]any
		skipped, why string
	}{
		{"outside the vault", planOp("create", "../evil.md"), "../evil.md", "路径无效"},
		{"no path", map[string]any{"op": "create"}, "（没有路径）", "路径无效"},
		{"not a string", map[string]any{"op": "create", "path": 123}, "123", "路径无效"},
		{"not a note", planOp("create", "data/table.csv"), "data/table.csv", "不是 Markdown 笔记"},
		{"update without .md", planOp("update", "Knowledge/Part"), "Knowledge/Part", "不是 Markdown 笔记"},
		{"new chat", planOp("create", "Chats/new.md"), "Chats/new.md", "对话文件夹"},
	} {
		t.Run(c.name, func(t *testing.T) {
			events, prompts := runPlan(t, agentVault(t), planOp("update", "Knowledge/b.md"), c.op)
			w, s := outcomeOf(events)
			if w != "update Knowledge/b.md" || s != c.skipped {
				t.Errorf("proposals %q, skipped %q, want %q", w, s, c.skipped)
			}
			if m := events[2].Message; !strings.HasPrefix(m, "（2/2）") || !strings.Contains(m, c.why) {
				t.Errorf("status %q", m)
			}
			if len(prompts) != 1 || !strings.Contains(prompts[0], c.skipped+" 没有写成") {
				t.Error("the writer is not told")
			}
		})
	}
	t.Run("past the limit", func(t *testing.T) {
		ops := []map[string]any{planOp("update", "Knowledge/b.md")}
		for range MaxAgentOperations - 1 {
			ops = append(ops, planOp("delete", "Inbox/old.md"))
		}
		ops = append(ops, planOp("create", "Knowledge/Part.md"), planOp("delete", "Inbox/a.md"))
		events, prompts := runPlan(t, agentVault(t), ops...)
		w, s := outcomeOf(events)
		if s != "Knowledge/Part.md" || !strings.Contains(events[2].Message, "15") || strings.Contains(w, "Part") || strings.Contains(w, "Inbox/a.md") {
			t.Errorf("proposals %q, skipped %q, status %q", w, s, events[2].Message)
		}
		if !strings.Contains(prompts[0], "Knowledge/Part.md 没有写成") {
			t.Error("the writer is not told")
		}
	})
	t.Run("protected files stay silent", func(t *testing.T) {
		v := agentVault(t)
		if _, err := v.WriteNote("Chats/c.md", "x\n", nil); err != nil {
			t.Fatal(err)
		}
		events, _ := runPlan(t, v, planOp("update", "Chats/c.md"), planOp("update", "AGENTS.md"), planOp("delete", "Missing.md"))
		if len(events) != 3 {
			t.Errorf("events %+v", events)
		}
	})
}

func TestAgentAddsMissingExtension(t *testing.T) {
	for path, want := range map[string]string{
		"Knowledge/Part": "create Knowledge/Part.md", "Knowledge/GPT-4.1": "create Knowledge/GPT-4.1.md",
		"Knowledge/b": "update Knowledge/b.md", "Knowledge/Part.md": "create Knowledge/Part.md",
	} {
		events, prompts := runPlan(t, agentVault(t), planOp("create", path))
		if w, s := outcomeOf(events); w != want || s != "" || len(prompts) != 1 {
			t.Errorf("%s: proposals %q, skipped %q", path, w, s)
		}
	}
}
