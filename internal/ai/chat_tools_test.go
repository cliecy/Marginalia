package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"marginalia/internal/vault"
	"marginalia/internal/vault/vaulttest"
)

type scriptedTurn struct {
	deltas []string
	res    TurnResult
	err    error
}

type scriptedStreamer struct {
	calls []struct {
		model string
		msgs  []ToolMessage
		tools []ToolDef
	}
	turns []scriptedTurn
}

func (s *scriptedStreamer) StreamTurn(_ context.Context, model string, msgs []ToolMessage, tools []ToolDef, onDelta func(string) error) (TurnResult, error) {
	idx := len(s.calls)
	s.calls = append(s.calls, struct {
		model string
		msgs  []ToolMessage
		tools []ToolDef
	}{model: model, msgs: append([]ToolMessage(nil), msgs...), tools: tools})
	if idx >= len(s.turns) {
		return TurnResult{}, nil
	}
	turn := s.turns[idx]
	if turn.err != nil {
		return TurnResult{}, turn.err
	}
	for _, d := range turn.deltas {
		if onDelta != nil {
			if err := onDelta(d); err != nil {
				return TurnResult{}, err
			}
		}
	}
	return turn.res, nil
}

func chatTestVault(t *testing.T) *vault.Vault {
	t.Helper()
	v, err := vault.New(vaulttest.Strings(t, map[string]string{
		"AGENTS.md":           "# 约定\n- 使用中文\n",
		"Knowledge/PPO.md":    "# PPO\n第一段：策略优化。\n\n第二段：裁剪目标函数。\n",
		"Knowledge/GRPO.md":   "# GRPO\n相关：[[PPO]]\n",
		"Knowledge/Dup.md":    "重复行\n中间\n重复行\n",
		"Chats/2026-01-01.md": "---\ntype: chat\nstatus: inbox\n---\n历史对话\n",
		"assets/diagram.png":  "PNGDATA",
	}))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRunChatReadOnlyLoopDoesNotModifyDisk(t *testing.T) {
	v := chatTestVault(t)
	llm := &scriptedStreamer{
		turns: []scriptedTurn{
			{
				deltas: []string{"我先查一下。"},
				res: TurnResult{
					Content: "我先查一下。",
					ToolCalls: []ToolCall{
						{ID: "c1", Type: "function", Function: ToolCallFunction{Name: "search_notes", Arguments: `{"query":"裁剪"}`}},
						{ID: "c2", Type: "function", Function: ToolCallFunction{Name: "read_note", Arguments: `{"path":"Knowledge/PPO.md"}`}},
						{ID: "c3", Type: "function", Function: ToolCallFunction{Name: "get_backlinks", Arguments: `{"path":"Knowledge/PPO.md"}`}},
					},
				},
			},
			{
				deltas: []string{"PPO 使用裁剪目标函数。"},
				res:    TurnResult{Content: "PPO 使用裁剪目标函数。"},
			},
		},
	}

	var events []ChatEvent
	err := RunChat(context.Background(), llm, v, 20000, ChatRequest{
		Model:   "m1",
		History: []Message{{Role: RoleUser, Content: "PPO 用了什么目标？"}},
		Scope:   ScopeVault,
	}, func(ev ChatEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("RunChat error: %v", err)
	}

	var text strings.Builder
	var statuses []string
	var proposals []*Proposal
	for _, ev := range events {
		text.WriteString(ev.Delta)
		if ev.Status != "" {
			statuses = append(statuses, ev.Status)
		}
		if ev.Proposal != nil {
			proposals = append(proposals, ev.Proposal)
		}
	}
	if text.String() != "我先查一下。\n\nPPO 使用裁剪目标函数。" {
		t.Errorf("text = %q", text.String())
	}
	if len(statuses) != 3 {
		t.Errorf("statuses = %v", statuses)
	}
	if len(proposals) != 0 {
		t.Errorf("unexpected proposals: %+v", proposals)
	}
	if len(llm.calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(llm.calls))
	}
	secondMsgs := llm.calls[1].msgs
	var toolOutputs []string
	for _, m := range secondMsgs {
		if m.Role == RoleTool && m.Content != nil {
			toolOutputs = append(toolOutputs, *m.Content)
		}
	}
	if len(toolOutputs) != 3 || !strings.Contains(toolOutputs[0], "Knowledge/PPO.md") ||
		!strings.Contains(toolOutputs[1], "裁剪目标函数") || !strings.Contains(toolOutputs[2], "Knowledge/GRPO.md") {
		t.Errorf("toolOutputs = %q", toolOutputs)
	}
}

func TestRunChatChainedEditsAndStagedRead(t *testing.T) {
	v := chatTestVault(t)
	diskNote, err := v.ReadNote("Knowledge/PPO.md")
	if err != nil {
		t.Fatal(err)
	}

	llm := &scriptedStreamer{
		turns: []scriptedTurn{
			{
				res: TurnResult{
					ToolCalls: []ToolCall{
						{
							ID:   "c1",
							Type: "function",
							Function: ToolCallFunction{
								Name:      "edit_note",
								Arguments: `{"path":"Knowledge/PPO.md","old_text":"第一段：策略优化。","new_text":"第一段：近端策略优化。","reason":"补充全称"}`,
							},
						},
					},
				},
			},
			{
				res: TurnResult{
					ToolCalls: []ToolCall{
						{
							ID:   "c2",
							Type: "function",
							Function: ToolCallFunction{
								Name:      "read_note",
								Arguments: `{"path":"Knowledge/PPO.md"}`,
							},
						},
						{
							ID:   "c3",
							Type: "function",
							Function: ToolCallFunction{
								Name:      "edit_note",
								Arguments: `{"path":"Knowledge/PPO.md","old_text":"第二段：裁剪目标函数。","new_text":"第二段：clip 裁剪目标。","reason":"精简表述"}`,
							},
						},
						{
							ID:   "c4",
							Type: "function",
							Function: ToolCallFunction{
								Name:      "write_note",
								Arguments: `{"path":"Inbox/总结.md","content":"# 总结\n\n要点","reason":"记录摘要"}`,
							},
						},
					},
				},
			},
			{
				deltas: []string{"已生成修改建议。"},
				res:    TurnResult{Content: "已生成修改建议。"},
			},
		},
	}

	var events []ChatEvent
	err = RunChat(context.Background(), llm, v, 20000, ChatRequest{
		History: []Message{{Role: RoleUser, Content: "改 PPO 并新建总结"}},
		Scope:   ScopeNote,
		Path:    "Knowledge/PPO.md",
	}, func(ev ChatEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("RunChat error: %v", err)
	}

	thirdMsgs := llm.calls[2].msgs
	var stagedRead string
	for _, m := range thirdMsgs {
		if m.Role == RoleTool && m.ToolCallID == "c2" && m.Content != nil {
			stagedRead = *m.Content
		}
	}
	if !strings.Contains(stagedRead, "status: staged") || !strings.Contains(stagedRead, "近端策略优化") {
		t.Errorf("staged read_note = %q", stagedRead)
	}

	afterDisk, _ := v.ReadNote("Knowledge/PPO.md")
	if afterDisk.Content != diskNote.Content {
		t.Fatalf("disk note was modified before apply")
	}
	if _, err := v.ReadNote("Inbox/总结.md"); err == nil {
		t.Fatalf("new note written to disk before apply")
	}

	var proposals []*Proposal
	for _, ev := range events {
		if ev.Proposal != nil {
			proposals = append(proposals, ev.Proposal)
		}
	}
	if len(proposals) != 2 {
		t.Fatalf("proposals = %+v, want 2", proposals)
	}

	p0 := proposals[0]
	if p0.Op != OpUpdate || p0.Path != "Knowledge/PPO.md" || p0.Before != diskNote.Content ||
		p0.BaseETag == nil || *p0.BaseETag != diskNote.ETag ||
		p0.After != "# PPO\n第一段：近端策略优化。\n\n第二段：clip 裁剪目标。\n" ||
		p0.Reason != "补充全称；精简表述" {
		t.Errorf("first proposal = %+v", p0)
	}
	p1 := proposals[1]
	if p1.Op != OpCreate || p1.Path != "Inbox/总结.md" || p1.Before != "" || p1.BaseETag != nil ||
		p1.After != "# 总结\n\n要点\n" {
		t.Errorf("second proposal = %+v", p1)
	}
}

func TestRunChatErrorRecoveryAndProtection(t *testing.T) {
	v := chatTestVault(t)
	llm := &scriptedStreamer{
		turns: []scriptedTurn{
			{
				res: TurnResult{
					ToolCalls: []ToolCall{
						{ID: "c1", Type: "function", Function: ToolCallFunction{Name: "edit_note", Arguments: `{bad json`}},
						{ID: "c2", Type: "function", Function: ToolCallFunction{Name: "edit_note", Arguments: `{"path":"Knowledge/PPO.md","old_text":"不存在","new_text":"x"}`}},
						{ID: "c3", Type: "function", Function: ToolCallFunction{Name: "edit_note", Arguments: `{"path":"Knowledge/Dup.md","old_text":"重复行","new_text":"x"}`}},
						{ID: "c4", Type: "function", Function: ToolCallFunction{Name: "write_note", Arguments: `{"path":"Chats/2026-01-01.md","content":"hack"}`}},
						{ID: "c5", Type: "function", Function: ToolCallFunction{Name: "write_note", Arguments: `{"path":"AGENTS.md","content":"hack"}`}},
						{ID: "c6", Type: "function", Function: ToolCallFunction{Name: "delete_note", Arguments: `{"path":"Chats/2026-01-01.md"}`}},
					},
				},
			},
			{
				deltas: []string{"无法修改受保护文件或未匹配文本。"},
				res:    TurnResult{Content: "无法修改受保护文件或未匹配文本。"},
			},
		},
	}

	var events []ChatEvent
	err := RunChat(context.Background(), llm, v, 20000, ChatRequest{
		History: []Message{{Role: RoleUser, Content: "test errors"}},
		Scope:   ScopeVault,
	}, func(ev ChatEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("RunChat error: %v", err)
	}

	for _, ev := range events {
		if ev.Proposal != nil {
			t.Fatalf("unexpected proposal on failed/protected calls: %+v", ev.Proposal)
		}
	}

	gotErrs := map[string]string{}
	for _, m := range llm.calls[1].msgs {
		if m.Role == RoleTool && m.Content != nil {
			gotErrs[m.ToolCallID] = *m.Content
		}
	}
	for id, substr := range map[string]string{
		"c1": "工具调用失败：参数 JSON 无效",
		"c2": "未在笔记中找到 old_text",
		"c3": "匹配到 2 处",
		"c4": "禁止修改受保护文件",
		"c5": "禁止修改受保护文件",
		"c6": "禁止修改受保护文件",
	} {
		if !strings.Contains(gotErrs[id], substr) {
			t.Errorf("call %s = %q, want substring %q", id, gotErrs[id], substr)
		}
	}
}

func TestRunChatMoveAndDeleteValidation(t *testing.T) {
	v := chatTestVault(t)
	llm := &scriptedStreamer{
		turns: []scriptedTurn{
			{
				res: TurnResult{
					ToolCalls: []ToolCall{
						{ID: "m_ok", Type: "function", Function: ToolCallFunction{Name: "move_note", Arguments: `{"path":"Knowledge/GRPO.md","to":"Knowledge/RL/GRPO.md","reason":"归类"}`}},
						{ID: "m_missing", Type: "function", Function: ToolCallFunction{Name: "move_note", Arguments: `{"path":"NoSuch.md","to":"B.md"}`}},
						{ID: "m_conflict", Type: "function", Function: ToolCallFunction{Name: "move_note", Arguments: `{"path":"Knowledge/Dup.md","to":"Knowledge/PPO.md"}`}},
						{ID: "d_ok", Type: "function", Function: ToolCallFunction{Name: "delete_note", Arguments: `{"path":"Knowledge/Dup.md","reason":"清理"}`}},
						{ID: "d_moved", Type: "function", Function: ToolCallFunction{Name: "delete_note", Arguments: `{"path":"Knowledge/GRPO.md"}`}},
					},
				},
			},
			{
				deltas: []string{"完成。"},
				res:    TurnResult{Content: "完成。"},
			},
		},
	}

	var proposals []*Proposal
	err := RunChat(context.Background(), llm, v, 20000, ChatRequest{
		History: []Message{{Role: RoleUser, Content: "整理"}},
		Scope:   ScopeVault,
	}, func(ev ChatEvent) error {
		if ev.Proposal != nil {
			proposals = append(proposals, ev.Proposal)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunChat error: %v", err)
	}
	if len(proposals) != 2 {
		t.Fatalf("proposals = %+v, want 2", proposals)
	}
	if proposals[0].Op != OpMove || proposals[0].Path != "Knowledge/GRPO.md" || proposals[0].To != "Knowledge/RL/GRPO.md" || proposals[0].BaseETag == nil {
		t.Errorf("move proposal = %+v", proposals[0])
	}
	if proposals[1].Op != OpDelete || proposals[1].Path != "Knowledge/Dup.md" || proposals[1].BaseETag == nil {
		t.Errorf("delete proposal = %+v", proposals[1])
	}

	toolMsgs := map[string]string{}
	for _, m := range llm.calls[1].msgs {
		if m.Role == RoleTool && m.Content != nil {
			toolMsgs[m.ToolCallID] = *m.Content
		}
	}
	if !strings.Contains(toolMsgs["m_missing"], "源路径不存在") {
		t.Errorf("m_missing = %q", toolMsgs["m_missing"])
	}
	if !strings.Contains(toolMsgs["m_conflict"], "目标路径已存在") {
		t.Errorf("m_conflict = %q", toolMsgs["m_conflict"])
	}
	if !strings.Contains(toolMsgs["d_moved"], "已有暂存操作") {
		t.Errorf("d_moved = %q", toolMsgs["d_moved"])
	}
}

func TestRunChatFallbackWhenToolsUnsupported(t *testing.T) {
	v := chatTestVault(t)
	llm := &scriptedStreamer{
		turns: []scriptedTurn{
			{err: &Error{Message: "bad request", StatusCode: http.StatusBadRequest}},
			{deltas: []string{"降级后的回答"}, res: TurnResult{Content: "降级后的回答"}},
		},
	}

	var events []ChatEvent
	err := RunChat(context.Background(), llm, v, 20000, ChatRequest{
		History: []Message{{Role: RoleUser, Content: "hello"}},
		Scope:   ScopeNote,
		Path:    "Knowledge/PPO.md",
	}, func(ev ChatEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("RunChat error: %v", err)
	}
	if len(llm.calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(llm.calls))
	}
	if len(llm.calls[0].tools) == 0 || llm.calls[1].tools != nil {
		t.Errorf("tools calls[0]=%d calls[1]=%v", len(llm.calls[0].tools), llm.calls[1].tools)
	}
	if strings.Contains(*llm.calls[1].msgs[0].Content, "edit_note") {
		t.Errorf("fallback system prompt still contains ChatToolsPrompt")
	}
	if !reflect.DeepEqual(events, []ChatEvent{{Delta: "降级后的回答"}}) {
		t.Errorf("events = %+v", events)
	}
}

func TestChatToolDefsJSONValid(t *testing.T) {
	defs := chatToolDefs()
	if len(defs) != 9 {
		t.Fatalf("len(defs) = %d, want 9", len(defs))
	}
	b, err := json.Marshal(defs)
	if err != nil || !strings.Contains(string(b), "edit_note") {
		t.Fatalf("marshal defs: %v", err)
	}
}

// read_note shows only the start of a long note, so write_note must not
// replace all of it; edit_note still works anywhere in it.
func TestRunChatWriteNoteKeepsLongNotes(t *testing.T) {
	v := chatTestVault(t)
	if _, err := v.WriteNote("Knowledge/Long.md", strings.Repeat("长", focusNoteLimit)+"\n尾巴\n", nil); err != nil {
		t.Fatal(err)
	}
	llm := &scriptedStreamer{turns: []scriptedTurn{
		{res: TurnResult{ToolCalls: []ToolCall{
			{ID: "c1", Type: "function", Function: ToolCallFunction{Name: "write_note", Arguments: `{"path":"Knowledge/Long.md","content":"短"}`}},
			{ID: "c2", Type: "function", Function: ToolCallFunction{Name: "edit_note", Arguments: `{"path":"Knowledge/Long.md","old_text":"尾巴","new_text":"结尾"}`}},
		}}},
		{res: TurnResult{Content: "好"}},
	}}
	var proposals []*Proposal
	err := RunChat(context.Background(), llm, v, 20000, ChatRequest{
		History: []Message{{Role: RoleUser, Content: "改写"}},
		Scope:   ScopeVault,
	}, func(ev ChatEvent) error {
		if ev.Proposal != nil {
			proposals = append(proposals, ev.Proposal)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range llm.calls[1].msgs {
		if m.ToolCallID == "c1" && !strings.Contains(*m.Content, "edit_note") {
			t.Errorf("write_note answered %q", *m.Content)
		}
	}
	if len(proposals) != 1 || !strings.HasSuffix(proposals[0].After, "长\n结尾\n") {
		t.Errorf("%d proposals, want only the edit", len(proposals))
	}
}

// An edited note, a changed AGENTS.md and a new date are in the very next
// request, tools or not.
func TestChatNextRequestHasCurrentNoteConventionsAndDate(t *testing.T) {
	for _, tools := range []bool{true, false} {
		v := chatTestVault(t)
		f := newFakeOpenAI(t)
		f.setChat(streamDeltas("好"))
		req := ChatRequest{Scope: ScopeNote, Path: "Knowledge/PPO.md", SessionID: "s", Tools: &tools, History: []Message{{Role: RoleUser, Content: "你好"}}}
		send := func() string {
			t.Helper()
			if err := RunChat(context.Background(), f.client(""), v, 20000, req, func(ChatEvent) error { return nil }); err != nil {
				t.Fatal(err)
			}
			var all strings.Builder
			reqs := f.recorded()
			for _, m := range reqs[len(reqs)-1].Body.Messages {
				all.WriteString(m.Content + "\n")
			}
			return all.String()
		}
		write := func(path, content string) {
			t.Helper()
			if _, err := v.WriteNote(path, content, nil); err != nil {
				t.Fatal(err)
			}
		}
		check := func(got string, want, unwanted []string) {
			t.Helper()
			for _, s := range want {
				if !strings.Contains(got, s) {
					t.Errorf("tools %v: the request lacks %q", tools, s)
				}
			}
			for _, s := range unwanted {
				if strings.Contains(got, s) {
					t.Errorf("tools %v: the request still has %q", tools, s)
				}
			}
		}
		before, after := []string{"旧正文", "旧约定", "今天是 2026-12-23。"}, []string{"新正文", "新约定", "今天是 2026-12-24。"}

		freezeClock(t, time.Date(2026, 12, 23, 23, 50, 0, 0, time.Local))
		write("Knowledge/PPO.md", "# PPO\n旧正文\n")
		write("AGENTS.md", "旧约定\n")
		check(send(), before, after)

		freezeClock(t, time.Date(2026, 12, 24, 0, 10, 0, 0, time.Local))
		write("Knowledge/PPO.md", "# PPO\n新正文\n")
		write("AGENTS.md", "新约定\n")
		req.History = append(req.History, Message{Role: RoleAssistant, Content: "好"}, Message{Role: RoleUser, Content: "写今天的日记"})
		check(send(), after, before)
	}
}

func TestChatSessionID(t *testing.T) {
	v := chatTestVault(t)
	first := []Message{{Role: RoleUser, Content: "总结"}}
	derived := chatSessionID(v, "", first)
	if !strings.HasPrefix(derived, "marginalia-chat-") || derived != sanitizeSessionID(derived) {
		t.Errorf("derived id = %q", derived)
	}
	later := append(first, Message{Role: RoleAssistant, Content: "好"}, Message{Role: RoleUser, Content: "继续"})
	if chatSessionID(v, " ", later) != derived {
		t.Error("the derived id changes between turns")
	}
	// The service knows the question: it must not be able to test guesses of
	// the folder.
	old := sessionHashKey
	sessionHashKey = []byte("another process")
	if chatSessionID(v, "", first) == derived {
		t.Error("the derived id does not depend on the secret key")
	}
	sessionHashKey = old
	if got := chatSessionID(v, "ui-1", first); got != "ui-1" {
		t.Errorf("explicit id = %q", got)
	}
	if got := chatSessionID(v, "", nil); got != "" {
		t.Errorf("id without a question = %q", got)
	}
}
