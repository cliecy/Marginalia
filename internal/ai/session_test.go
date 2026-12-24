package ai

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"marginalia/internal/vault"
	"marginalia/internal/vault/vaulttest"
)

func msgContent(m ToolMessage) string {
	if m.Content == nil {
		return ""
	}
	return *m.Content
}

func assertPrefixIdentical(t *testing.T, label string, prev, next []ToolMessage) {
	t.Helper()
	if len(next) < len(prev) {
		t.Fatalf("%s: next has %d messages, fewer than prev %d", label, len(next), len(prev))
	}
	for i := range prev {
		if !reflect.DeepEqual(prev[i], next[i]) {
			t.Fatalf("%s: message[%d] mutated between turns:\n prev = %+v (content=%q)\n next = %+v (content=%q)",
				label, i, prev[i], msgContent(prev[i]), next[i], msgContent(next[i]))
		}
	}
}

func TestSessionAppendOnlyAcrossEditsSwitchesAndSelection(t *testing.T) {
	freezeClock(t, time.Date(2026, 12, 23, 23, 55, 0, 0, time.Local))
	v := chatTestVault(t)
	store := NewSessionStore()

	run := func(llm *scriptedStreamer, req ChatRequest) {
		t.Helper()
		req.Sessions = store
		if err := RunChat(context.Background(), llm, v, 20000, req, func(ChatEvent) error { return nil }); err != nil {
			t.Fatalf("RunChat error: %v", err)
		}
	}

	// Turn 1: ScopeNote on PPO.md with a selection.
	llm1 := &scriptedStreamer{turns: []scriptedTurn{{deltas: []string{"回答1"}, res: TurnResult{Content: "回答1"}}}}
	run(llm1, ChatRequest{
		Model:     "claude-sonnet",
		SessionID: "chat-1",
		Scope:     ScopeNote,
		Path:      "Knowledge/PPO.md",
		Selection: "策略优化",
		History:   []Message{{Role: RoleUser, Content: "解释这段"}},
	})
	turn1Msgs := llm1.calls[0].msgs
	if strings.Contains(msgContent(turn1Msgs[0]), "Knowledge/PPO.md") || strings.Contains(msgContent(turn1Msgs[0]), "策略优化") {
		t.Fatalf("turn 1 system prompt leaked volatile note/selection:\n%s", msgContent(turn1Msgs[0]))
	}
	if !strings.Contains(msgContent(turn1Msgs[0]), ChatToolsPrompt) {
		t.Fatalf("turn 1 system prompt missing ChatToolsPrompt")
	}
	if !strings.Contains(msgContent(turn1Msgs[1]), `<note path="Knowledge/PPO.md">`) ||
		!strings.Contains(msgContent(turn1Msgs[1]), "<selection>\n策略优化\n</selection>") {
		t.Fatalf("turn 1 user message missing note/selection:\n%s", msgContent(turn1Msgs[1]))
	}

	// Turn 2: Same note unchanged, selection cleared (as AIPanel does), AND clock crosses midnight!
	freezeClock(t, time.Date(2026, 12, 24, 0, 5, 0, 0, time.Local))
	llm2 := &scriptedStreamer{turns: []scriptedTurn{{deltas: []string{"回答2"}, res: TurnResult{Content: "回答2"}}}}
	run(llm2, ChatRequest{
		Model:     "claude-sonnet",
		SessionID: "chat-1",
		Scope:     ScopeNote,
		Path:      "Knowledge/PPO.md",
		History: []Message{
			{Role: RoleUser, Content: "解释这段"},
			{Role: RoleAssistant, Content: "回答1"},
			{Role: RoleUser, Content: "举个例子"},
		},
	})
	turn2Msgs := llm2.calls[0].msgs
	assertPrefixIdentical(t, "turn1->turn2 (unchanged note, cleared selection, midnight)", turn1Msgs, turn2Msgs)
	// Turn 2 user message should have zero redundant context block!
	if got := msgContent(turn2Msgs[len(turn2Msgs)-1]); got != "举个例子" {
		t.Errorf("turn 2 user message unnecessarily included context:\n%s", got)
	}

	// Turn 3: User edits PPO.md on disk (e.g. typed or applied a proposal).
	if _, err := v.WriteNote("Knowledge/PPO.md", "# PPO\n第一段：近端策略优化（已编辑）。\n", nil); err != nil {
		t.Fatal(err)
	}
	llm3 := &scriptedStreamer{turns: []scriptedTurn{{deltas: []string{"回答3"}, res: TurnResult{Content: "回答3"}}}}
	run(llm3, ChatRequest{
		Model:     "claude-sonnet",
		SessionID: "chat-1",
		Scope:     ScopeNote,
		Path:      "Knowledge/PPO.md",
		History: []Message{
			{Role: RoleUser, Content: "解释这段"},
			{Role: RoleAssistant, Content: "回答1"},
			{Role: RoleUser, Content: "举个例子"},
			{Role: RoleAssistant, Content: "回答2"},
			{Role: RoleUser, Content: "看下修改后的第一段"},
		},
	})
	turn3Msgs := llm3.calls[0].msgs
	assertPrefixIdentical(t, "turn2->turn3 (note edited)", turn2Msgs, turn3Msgs)
	last3 := msgContent(turn3Msgs[len(turn3Msgs)-1])
	if !strings.Contains(last3, "用户当前打开的笔记已更新：") || !strings.Contains(last3, "近端策略优化（已编辑）") {
		t.Errorf("turn 3 did not append updated note delta:\n%s", last3)
	}

	// Turn 4: User switches to GRPO.md.
	llm4 := &scriptedStreamer{turns: []scriptedTurn{{deltas: []string{"回答4"}, res: TurnResult{Content: "回答4"}}}}
	run(llm4, ChatRequest{
		Model:     "claude-sonnet",
		SessionID: "chat-1",
		Scope:     ScopeNote,
		Path:      "Knowledge/GRPO.md",
		History: []Message{
			{Role: RoleUser, Content: "解释这段"},
			{Role: RoleAssistant, Content: "回答1"},
			{Role: RoleUser, Content: "举个例子"},
			{Role: RoleAssistant, Content: "回答2"},
			{Role: RoleUser, Content: "看下修改后的第一段"},
			{Role: RoleAssistant, Content: "回答3"},
			{Role: RoleUser, Content: "和这篇对比一下"},
		},
	})
	turn4Msgs := llm4.calls[0].msgs
	assertPrefixIdentical(t, "turn3->turn4 (switched note)", turn3Msgs, turn4Msgs)
	last4 := msgContent(turn4Msgs[len(turn4Msgs)-1])
	if !strings.Contains(last4, "用户切换到了笔记：") || !strings.Contains(last4, `<note path="Knowledge/GRPO.md">`) {
		t.Errorf("turn 4 missing switched note:\n%s", last4)
	}

	// Turn 5: User switches BACK to PPO.md (unchanged since turn 3) — should not re-dump full text!
	llm5 := &scriptedStreamer{turns: []scriptedTurn{{deltas: []string{"回答5"}, res: TurnResult{Content: "回答5"}}}}
	run(llm5, ChatRequest{
		Model:     "claude-sonnet",
		SessionID: "chat-1",
		Scope:     ScopeNote,
		Path:      "Knowledge/PPO.md",
		History: []Message{
			{Role: RoleUser, Content: "解释这段"},
			{Role: RoleAssistant, Content: "回答1"},
			{Role: RoleUser, Content: "举个例子"},
			{Role: RoleAssistant, Content: "回答2"},
			{Role: RoleUser, Content: "看下修改后的第一段"},
			{Role: RoleAssistant, Content: "回答3"},
			{Role: RoleUser, Content: "和这篇对比一下"},
			{Role: RoleAssistant, Content: "回答4"},
			{Role: RoleUser, Content: "回到 PPO 继续"},
		},
	})
	turn5Msgs := llm5.calls[0].msgs
	assertPrefixIdentical(t, "turn4->turn5 (switched back to unchanged note)", turn4Msgs, turn5Msgs)
	last5 := msgContent(turn5Msgs[len(turn5Msgs)-1])
	if !strings.Contains(last5, "用户切换回了笔记：Knowledge/PPO.md") || strings.Contains(last5, `<note path="Knowledge/PPO.md">`) {
		t.Errorf("turn 5 should note switch-back without re-sending full body:\n%s", last5)
	}
}

func TestSessionReplaysToolTranscriptAndHandlesModelSwitch(t *testing.T) {
	v := chatTestVault(t)
	store := NewSessionStore()

	// Turn 1 uses a read_note tool call before giving its answer.
	llm1 := &scriptedStreamer{
		turns: []scriptedTurn{
			{
				deltas: []string{"我先查一下。"},
				res: TurnResult{
					Content: "我先查一下。",
					ToolCalls: []ToolCall{{
						ID:       "call_1",
						Type:     "function",
						Function: ToolCallFunction{Name: "read_note", Arguments: `{"path":"Knowledge/PPO.md"}`},
					}},
				},
			},
			{
				deltas: []string{"PPO 用裁剪目标函数。"},
				res:    TurnResult{Content: "PPO 用裁剪目标函数。"},
			},
		},
	}
	err := RunChat(context.Background(), llm1, v, 20000, ChatRequest{
		Model:     "claude-sonnet",
		SessionID: "chat-tools",
		Scope:     ScopeVault,
		History:   []Message{{Role: RoleUser, Content: "PPO 用了什么目标？"}},
		Sessions:  store,
	}, func(ChatEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	round2Prefix := llm1.calls[1].msgs

	// Turn 2 with the same model replays the exact tool_calls + tool result transcript!
	llm2 := &scriptedStreamer{turns: []scriptedTurn{{deltas: []string{"好的"}, res: TurnResult{Content: "好的"}}}}
	err = RunChat(context.Background(), llm2, v, 20000, ChatRequest{
		Model:     "claude-sonnet",
		SessionID: "chat-tools",
		Scope:     ScopeVault,
		History: []Message{
			{Role: RoleUser, Content: "PPO 用了什么目标？"},
			{Role: RoleAssistant, Content: "我先查一下。\n\nPPO 用裁剪目标函数。"},
			{Role: RoleUser, Content: "那 GRPO 呢？"},
		},
		Sessions: store,
	}, func(ChatEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	turn2Msgs := llm2.calls[0].msgs
	assertPrefixIdentical(t, "turn1(round2)->turn2 tool transcript replay", round2Prefix, turn2Msgs)
	// Also verify ScopeVault with tools did not inject redundant search dumps on turn 2.
	if got := msgContent(turn2Msgs[len(turn2Msgs)-1]); got != "那 GRPO 呢？" {
		t.Errorf("turn 2 ScopeVault user message = %q, want plain follow-up", got)
	}

	// Turn 2b: Switching to a different model skips tool_calls replay cleanly while keeping user context frozen.
	llm3 := &scriptedStreamer{turns: []scriptedTurn{{deltas: []string{"ok"}, res: TurnResult{Content: "ok"}}}}
	err = RunChat(context.Background(), llm3, v, 20000, ChatRequest{
		Model:     "gpt-5",
		SessionID: "chat-tools",
		Scope:     ScopeVault,
		History: []Message{
			{Role: RoleUser, Content: "PPO 用了什么目标？"},
			{Role: RoleAssistant, Content: "我先查一下。\n\nPPO 用裁剪目标函数。"},
			{Role: RoleUser, Content: "那 GRPO 呢？"},
		},
		Sessions: store,
	}, func(ChatEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range llm3.calls[0].msgs {
		if m.Role == RoleTool || len(m.ToolCalls) > 0 {
			t.Errorf("model switch should not replay previous model's tool transcript: %+v", m)
		}
	}
}

func TestSessionRegenerateReusesExactFrozenTurn(t *testing.T) {
	v := chatTestVault(t)
	store := NewSessionStore()

	llm1 := &scriptedStreamer{turns: []scriptedTurn{{deltas: []string{"初版"}, res: TurnResult{Content: "初版"}}}}
	req := ChatRequest{
		Model:     "claude-sonnet",
		SessionID: "chat-regen",
		Scope:     ScopeNote,
		Path:      "Knowledge/PPO.md",
		Selection: "裁剪",
		History:   []Message{{Role: RoleUser, Content: "润色一下"}},
		Sessions:  store,
	}
	if err := RunChat(context.Background(), llm1, v, 20000, req, func(ChatEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}

	// User clicks Regenerate: identical request reuses exact frozen turn.
	llm2 := &scriptedStreamer{turns: []scriptedTurn{{deltas: []string{"新版"}, res: TurnResult{Content: "新版"}}}}
	if err := RunChat(context.Background(), llm2, v, 20000, req, func(ChatEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(llm1.calls[0].msgs, llm2.calls[0].msgs) {
		t.Errorf("regenerate changed prompt messages")
	}
}

func TestHitToolLimitPreservesToolsForCache(t *testing.T) {
	v := chatTestVault(t)
	turns := make([]scriptedTurn, 0, maxChatToolRounds+1)
	for i := range maxChatToolRounds {
		turns = append(turns, scriptedTurn{
			res: TurnResult{
				ToolCalls: []ToolCall{{
					ID:       fmt.Sprintf("c%d", i),
					Type:     "function",
					Function: ToolCallFunction{Name: "get_conventions", Arguments: `{}`},
				}},
			},
		})
	}
	turns = append(turns, scriptedTurn{
		deltas: []string{"总结完成。"},
		res:    TurnResult{Content: "总结完成。"},
	})
	llm := &scriptedStreamer{turns: turns}

	var gotText strings.Builder
	err := RunChat(context.Background(), llm, v, 20000, ChatRequest{
		Model:   "claude-sonnet",
		Scope:   ScopeVault,
		History: []Message{{Role: RoleUser, Content: "一直查"}},
	}, func(ev ChatEvent) error {
		gotText.WriteString(ev.Delta)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(llm.calls) != maxChatToolRounds+1 {
		t.Fatalf("calls = %d, want %d", len(llm.calls), maxChatToolRounds+1)
	}
	lastCall := llm.calls[maxChatToolRounds]
	if len(lastCall.tools) == 0 || !reflect.DeepEqual(lastCall.tools, llm.calls[0].tools) {
		t.Errorf("hitToolLimit dropped or modified tools slice: got %d, want %d", len(lastCall.tools), len(llm.calls[0].tools))
	}
	assertPrefixIdentical(t, "round7->wrapup", llm.calls[maxChatToolRounds-1].msgs, lastCall.msgs)
	if gotText.String() != "总结完成。" {
		t.Errorf("gotText = %q", gotText.String())
	}
}

func TestScopeNoteRespectsMapRichLimit(t *testing.T) {
	files := map[string]string{}
	for i := range mapRichLimit + 5 {
		files[fmt.Sprintf("Note%03d.md", i)] = fmt.Sprintf("# Title %03d\nSummary text %03d\n", i, i)
	}
	v, err := vault.New(vaulttest.Strings(t, files))
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := BuildChatMessages(v, 200000, []Message{{Role: RoleUser, Content: "hi"}}, ScopeNote, "Note000.md", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msgs[1].Content, "只列路径与标题") {
		t.Errorf("ScopeNote with >%d notes should switch to lean map:\n%.300s", mapRichLimit, msgs[1].Content)
	}
	if strings.Contains(msgs[1].Content, "Summary text 001") {
		t.Errorf("ScopeNote with >%d notes leaked rich summaries into note map", mapRichLimit)
	}
}

func TestFallbackSessionIDForStatelessClients(t *testing.T) {
	v := chatTestVault(t)
	store := NewSessionStore()

	llm1 := &scriptedStreamer{turns: []scriptedTurn{{deltas: []string{"A1"}, res: TurnResult{Content: "A1"}}}}
	if err := RunChat(context.Background(), llm1, v, 20000, ChatRequest{
		Model:    "m1",
		Scope:    ScopeNote,
		Path:     "Knowledge/PPO.md",
		History:  []Message{{Role: RoleUser, Content: "什么是 PPO？"}},
		Sessions: store,
	}, func(ChatEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}

	llm2 := &scriptedStreamer{turns: []scriptedTurn{{deltas: []string{"A2"}, res: TurnResult{Content: "A2"}}}}
	if err := RunChat(context.Background(), llm2, v, 20000, ChatRequest{
		Model: "m1",
		Scope: ScopeNote,
		Path:  "Knowledge/PPO.md",
		History: []Message{
			{Role: RoleUser, Content: "什么是 PPO？"},
			{Role: RoleAssistant, Content: "A1"},
			{Role: RoleUser, Content: "继续展开"},
		},
		Sessions: store,
	}, func(ChatEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}

	assertPrefixIdentical(t, "stateless REST caller turn1->turn2", llm1.calls[0].msgs, llm2.calls[0].msgs)
}
