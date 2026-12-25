package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// These tests check what POST /api/ai/chat really sends to the AI service over
// several turns: every request must carry the vault as it is now, and nothing
// from the context of earlier turns.

// chatTurn is one request of a conversation.
type chatTurn struct {
	question, scope, path, selection, model string
}

// conversation is a client that, like the app, keeps the visible messages and
// sends all of them with every question.
type conversation struct {
	t       *testing.T
	c       *client
	id      string // session_id ("" = none, like older REST clients)
	history []jsonMap
}

// ask sends one turn, adds question and answer to the history and returns the
// answer.
func (cv *conversation) ask(turn chatTurn) string {
	cv.t.Helper()
	cv.history = append(cv.history, jsonMap{"role": "user", "content": turn.question})
	body := jsonMap{"messages": cv.history, "scope": turn.scope, "path": turn.path, "selection": turn.selection, "model": turn.model}
	if cv.id != "" {
		body["session_id"] = cv.id
	}
	res := cv.c.do("POST", "/api/ai/chat", body)
	expect(cv.t, res, 200)
	if strings.Contains(res.Body.String(), `"error"`) {
		cv.t.Fatalf("chat failed: %s", res.Body)
	}
	var answer strings.Builder
	for line := range strings.Lines(res.Body.String()) {
		var ev struct {
			Delta string `json:"delta"`
		}
		if data, ok := strings.CutPrefix(line, "data: "); ok && json.Unmarshal([]byte(data), &ev) == nil {
			answer.WriteString(ev.Delta)
		}
	}
	cv.history = append(cv.history, jsonMap{"role": "assistant", "content": answer.String()})
	return answer.String()
}

func streamText(w http.ResponseWriter, text string) {
	data, _ := json.Marshal(jsonMap{"choices": []any{jsonMap{"delta": jsonMap{"content": text}}}})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
}

func streamToolCall(w http.ResponseWriter, text, id, name, args string) {
	data, _ := json.Marshal(jsonMap{"choices": []any{jsonMap{"delta": jsonMap{
		"content":    text,
		"tool_calls": []any{jsonMap{"index": 0, "id": id, "type": "function", "function": jsonMap{"name": name, "arguments": args}}},
	}}}})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
}

// answering is a fake AI service that always answers with text.
func answering(t *testing.T) *fakeOpenAI {
	ai := newFakeOpenAI(t)
	ai.chatFn = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) { streamText(w, "好的。") }
	return ai
}

// sentMessages returns the messages of request i (negative: from the end),
// each as its JSON.
func (f *fakeOpenAI) sentMessages(t *testing.T, i int) []string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if i < 0 {
		i += len(f.requests)
	}
	if i < 0 || i >= len(f.requests) {
		t.Fatalf("no request %d of %d", i, len(f.requests))
	}
	var out []string
	for _, m := range f.requests[i]["messages"].([]any) {
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(data))
	}
	return out
}

func (f *fakeOpenAI) lastPrompt(t *testing.T) string {
	t.Helper()
	return strings.Join(f.sentMessages(t, -1), "\n")
}

func checkPrompt(t *testing.T, prompt string, want, unwanted []string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(prompt, s) {
			t.Errorf("the request lacks %q", s)
		}
	}
	for _, s := range unwanted {
		if strings.Contains(prompt, s) {
			t.Errorf("the request still has %q", s)
		}
	}
}

func putNote(t *testing.T, c *client, path, content string) {
	t.Helper()
	expect(t, c.do("PUT", "/api/note", jsonMap{"path": path, "content": content}), 200)
}

// filler keeps the text after it out of the 100-character summary in the index.
var filler = strings.Repeat("前文。", 60) + "\n\n"

func TestChatNeverSendsOldTextOfAChangedNote(t *testing.T) {
	t.Run("opened earlier", func(t *testing.T) {
		ai := answering(t)
		c := aiFixture(t, ai).loggedIn()
		cv := &conversation{t: t, c: c, id: "s"}
		putNote(t, c, "Plan.md", "# Plan\n"+filler+"OLD-LINE\n")
		cv.ask(chatTurn{question: "总结", scope: "note", path: "Plan.md"})
		checkPrompt(t, ai.lastPrompt(t), []string{"OLD-LINE"}, nil)
		putNote(t, c, "Plan.md", "# Plan\n"+filler+"NEW-LINE\n")
		cv.ask(chatTurn{question: "重写 Plan", scope: "note", path: "A.md"})
		checkPrompt(t, ai.lastPrompt(t), []string{"about A"}, []string{"OLD-LINE"})
	})
	t.Run("read with a tool", func(t *testing.T) {
		ai := newFakeOpenAI(t)
		calls := 0
		ai.chatFn = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
			if calls++; calls == 1 {
				streamToolCall(w, "", "c1", "read_note", `{"path":"Plan.md"}`)
				return
			}
			streamText(w, "好的。")
		}
		c := aiFixture(t, ai).loggedIn()
		cv := &conversation{t: t, c: c, id: "s"}
		putNote(t, c, "Plan.md", "# Plan\n"+filler+"OLD-LINE\n")
		cv.ask(chatTurn{question: "看看计划", scope: "note", path: "A.md"})
		checkPrompt(t, ai.lastPrompt(t), []string{"OLD-LINE"}, nil)
		putNote(t, c, "Plan.md", "# Plan\n"+filler+"NEW-LINE\n")
		cv.ask(chatTurn{question: "重写它", scope: "note", path: "A.md"})
		checkPrompt(t, ai.lastPrompt(t), nil, []string{"OLD-LINE"})
	})
	for _, id := range []string{"s", ""} {
		t.Run("found by search, session_id "+id, func(t *testing.T) {
			ai := answering(t)
			c := aiFixture(t, ai).loggedIn()
			putNote(t, c, "Todo.md", "# Todo\n"+filler+"zebra OLD-LINE\n")
			first := &conversation{t: t, c: c, id: id}
			first.ask(chatTurn{question: "zebra", scope: "vault"})
			checkPrompt(t, ai.lastPrompt(t), []string{"OLD-LINE"}, nil)
			putNote(t, c, "Todo.md", "# Todo\n"+filler+"zebra NEW-LINE\n")
			// The same question again: regenerate, or a script on a timer.
			(&conversation{t: t, c: c, id: id}).ask(chatTurn{question: "zebra", scope: "vault"})
			checkPrompt(t, ai.lastPrompt(t), []string{"NEW-LINE"}, []string{"OLD-LINE"})
			// And as a later turn of the conversation.
			first.ask(chatTurn{question: "zebra", scope: "vault"})
			checkPrompt(t, ai.lastPrompt(t), []string{"NEW-LINE"}, []string{"OLD-LINE"})
		})
	}
}

func TestChatSendsWholeNoteOpenedAfterClippedSearchHit(t *testing.T) {
	ai := answering(t)
	c := aiFixture(t, ai).loggedIn()
	putNote(t, c, "Long.md", "# Long\nzebra\n"+strings.Repeat("长", 9000)+"\nTHE-ENDING\n")
	cv := &conversation{t: t, c: c, id: "s"}
	cv.ask(chatTurn{question: "zebra", scope: "vault"})
	checkPrompt(t, ai.lastPrompt(t), []string{"（已截断）"}, []string{"THE-ENDING"})
	for _, scope := range []string{"note", "vault"} {
		cv.ask(chatTurn{question: "重写这篇", scope: scope, path: "Long.md"})
		checkPrompt(t, ai.lastPrompt(t), []string{"THE-ENDING"}, []string{"（已截断）"})
	}
}

func TestChatScopeNoneSendsOnlyTheConversation(t *testing.T) {
	ai := answering(t)
	c := aiFixture(t, ai).loggedIn()
	putNote(t, c, "Diary.md", "# Diary\n"+filler+"SECRET\n")
	cv := &conversation{t: t, c: c, id: "s"}
	cv.ask(chatTurn{question: "总结", scope: "note", path: "Diary.md", selection: "SELECTED"})
	cv.ask(chatTurn{question: "Diary", scope: "vault"})
	checkPrompt(t, ai.lastPrompt(t), []string{"SECRET"}, []string{"SELECTED"})
	cv.ask(chatTurn{question: "你好", scope: "none", path: "Diary.md"})
	msgs := ai.sentMessages(t, -1)
	checkPrompt(t, strings.Join(msgs, "\n"), []string{"总结", "你好"}, []string{"SECRET", "SELECTED", "Diary.md", "笔记库索引"})
	if len(msgs) != 6 {
		t.Errorf("%d messages, want the system message and 5 turns", len(msgs))
	}
}

func TestChatEarlierNotesDoNotReachAnotherModelOrService(t *testing.T) {
	local, cloud := answering(t), answering(t)
	f := aiFixture(t, local)
	c := f.loggedIn()
	putNote(t, c, "Diary.md", "# Diary\n"+filler+"SECRET\n")
	private := []string{"SECRET", "SELECTED"}

	cv := &conversation{t: t, c: c, id: "s"}
	cv.ask(chatTurn{question: "总结", scope: "note", path: "Diary.md", selection: "SELECTED", model: "m1"})
	checkPrompt(t, local.lastPrompt(t), private, nil)
	cv.ask(chatTurn{question: "这篇呢", scope: "note", path: "A.md", model: "m2"})
	checkPrompt(t, local.lastPrompt(t), []string{"about A"}, private)

	if _, err := f.core.Update(func(s *settingsT) error { s.AI.BaseURL = cloud.URL + "/v1"; return nil }); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"note", "none"} {
		cv.ask(chatTurn{question: "再看看", scope: scope, path: "A.md", model: "m1"})
		checkPrompt(t, cloud.lastPrompt(t), []string{"再看看"}, private)
	}
}

func TestChatConversationsWithoutSessionIDStaySeparate(t *testing.T) {
	ai := answering(t)
	c := aiFixture(t, ai).loggedIn()
	putNote(t, c, "Diary.md", "# Diary\n"+filler+"SECRET\n")
	mine, other := &conversation{t: t, c: c}, &conversation{t: t, c: c}
	mine.ask(chatTurn{question: "总结这篇笔记", scope: "note", path: "A.md"})
	other.ask(chatTurn{question: "总结这篇笔记", scope: "note", path: "Diary.md", selection: "SELECTED"})
	mine.ask(chatTurn{question: "翻译成英文", scope: "note", path: "A.md"})
	checkPrompt(t, ai.lastPrompt(t), []string{"about A"}, []string{"SECRET", "SELECTED"})
}

func TestChatPromptDoesNotGrowWithEditsAndToolResults(t *testing.T) {
	ai := newFakeOpenAI(t)
	calls := 0
	ai.chatFn = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		if calls++; calls%2 == 1 {
			streamToolCall(w, "", fmt.Sprintf("c%d", calls), "read_note", `{"path":"Other.md"}`)
			return
		}
		streamText(w, "好的。")
	}
	c := aiFixture(t, ai).loggedIn()
	putNote(t, c, "Other.md", strings.Repeat("别", 15000))
	cv := &conversation{t: t, c: c, id: "s"}
	var first int
	for turn := 1; turn <= 12; turn++ {
		putNote(t, c, "Long.md", fmt.Sprintf("版本 %02d\n", turn)+strings.Repeat("长", 19000))
		cv.ask(chatTurn{question: "看看", scope: "note", path: "Long.md"})
		prompt := ai.lastPrompt(t)
		size := utf8.RuneCountInString(prompt)
		if turn == 1 {
			first = size
		}
		if size > first+2000 {
			t.Fatalf("turn %d sends %d characters, turn 1 sent %d", turn, size, first)
		}
		checkPrompt(t, prompt, []string{fmt.Sprintf("版本 %02d", turn)}, nil)
	}
}

func TestChatUsesCurrentIndexSearchHitsAndConventions(t *testing.T) {
	ai := answering(t)
	c := aiFixture(t, ai).loggedIn()
	putNote(t, c, "Old.md", "# Old\n")
	putNote(t, c, "AGENTS.md", "RULE-ONE\n")
	cv := &conversation{t: t, c: c, id: "s"}
	cv.ask(chatTurn{question: "有哪些笔记", scope: "note", path: "A.md"})
	checkPrompt(t, ai.lastPrompt(t), []string{"- Old.md", "RULE-ONE"}, nil)

	expect(t, c.do("DELETE", "/api/note?path=Old.md", nil), 200)
	putNote(t, c, "Fresh.md", "# Fresh\n"+filler+"zebra HIT\n")
	putNote(t, c, "AGENTS.md", "RULE-TWO\n")
	cv.ask(chatTurn{question: "现在呢", scope: "note", path: "A.md"})
	checkPrompt(t, ai.lastPrompt(t), []string{"- Fresh.md", "RULE-TWO"}, []string{"Old.md", "RULE-ONE"})

	// Switching to the whole vault attaches the matching notes at once.
	cv.ask(chatTurn{question: "zebra", scope: "vault"})
	checkPrompt(t, ai.lastPrompt(t), []string{"HIT"}, nil)
}

func TestChatRoundLimitEndsWithoutTools(t *testing.T) {
	ai := newFakeOpenAI(t)
	ai.chatFn = func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		if body["tools"] != nil {
			streamToolCall(w, "", "c1", "search_notes", `{"query":"x"}`)
			return
		}
		streamText(w, "真正的总结")
	}
	c := aiFixture(t, ai).loggedIn()
	cv := &conversation{t: t, c: c, id: "s"}
	if got := cv.ask(chatTurn{question: "一直查", scope: "vault"}); got != "真正的总结" {
		t.Errorf("answer = %q", got)
	}
	last := ai.sentMessages(t, -1)
	if len(ai.requests) != 9 || !strings.Contains(last[len(last)-1], `"role":"tool"`) {
		t.Errorf("%d requests, the last ends with %s", len(ai.requests), last[len(last)-1])
	}
}

// Some services refuse assistant messages without text, which is what the app
// keeps for a turn that only made proposals.
func TestChatFillsEmptyAnswers(t *testing.T) {
	ai := answering(t)
	c := aiFixture(t, ai).loggedIn()
	cv := &conversation{t: t, c: c, history: []jsonMap{{"role": "user", "content": "改一下"}, {"role": "assistant", "content": ""}}}
	cv.ask(chatTurn{question: "继续", scope: "note", path: "A.md"})
	if got := ai.sentMessages(t, -1); len(got) != 4 || !strings.Contains(got[2], "没有文字回复") {
		t.Errorf("messages = %s", got)
	}
}

// What a prompt cache can reuse while the vault stays the same: the whole system
// message, with the index and the open note, and every earlier turn, even when
// each question comes with another selection.
func TestChatKeepsStablePrefixWhileTheVaultIsUnchanged(t *testing.T) {
	ai := answering(t)
	c := aiFixture(t, ai).loggedIn()
	cv := &conversation{t: t, c: c, id: "ui-1"}
	const turns = 5
	for i := range turns {
		cv.ask(chatTurn{question: fmt.Sprintf("问题 %d", i), scope: "note", path: "A.md", selection: fmt.Sprintf("选区 %d", i)})
	}
	want := []string{ai.sentMessages(t, 0)[0]}
	checkPrompt(t, want[0], []string{"笔记库索引", "about A", "see [[B]]"}, []string{"选区"})
	for i := range turns {
		got := ai.sentMessages(t, i)
		if len(got) != len(want)+1 || !slices.Equal(got[:len(want)], want) {
			t.Errorf("turn %d: system message or history changed:\n got %s\nwant %s", i+1, got, want)
		}
		checkPrompt(t, got[len(got)-1], []string{fmt.Sprintf("选区 %d", i), fmt.Sprintf("问题 %d", i)}, nil)
		if ai.headers[i].Get("X-Session-Id") != "ui-1" || ai.requests[i]["prompt_cache_key"] != "ui-1" {
			t.Errorf("turn %d: session %q, cache key %v", i+1, ai.headers[i].Get("X-Session-Id"), ai.requests[i]["prompt_cache_key"])
		}
		for _, m := range cv.history[2*i : 2*i+2] {
			data, _ := json.Marshal(m)
			want = append(want, string(data))
		}
	}
}

// When notes change, the reusable part ends where the change starts: everything
// before the index always stays, and the index too unless an entry changed.
func TestChatKeepsStablePrefixUpToTheIndexAfterEdits(t *testing.T) {
	ai := answering(t)
	c := aiFixture(t, ai).loggedIn()
	putNote(t, c, "AGENTS.md", "约定\n")
	putNote(t, c, "A.md", "# A\n"+filler+"第一版\n")
	cv := &conversation{t: t, c: c, id: "ui-1"}
	cut := func(mark string) string {
		t.Helper()
		before, _, ok := strings.Cut(ai.sentMessages(t, -1)[0], mark)
		if !ok {
			t.Fatalf("the system message lacks %q", mark)
		}
		return before
	}
	cv.ask(chatTurn{question: "一", scope: "note", path: "A.md"})
	upToNote, upToIndex := cut("用户当前打开的笔记"), cut("# 笔记库索引")
	checkPrompt(t, upToIndex, []string{"edit_note", "约定", "今天是 "}, nil)

	putNote(t, c, "A.md", "# A\n"+filler+"第二版\n") // below the summary shown in the index
	cv.ask(chatTurn{question: "二", scope: "note", path: "A.md"})
	if cut("用户当前打开的笔记") != upToNote {
		t.Error("editing the note's body changed the text before the note")
	}
	putNote(t, c, "New.md", "# New\n")
	cv.ask(chatTurn{question: "三", scope: "note", path: "New.md"})
	if cut("# 笔记库索引") != upToIndex {
		t.Error("a new note changed the text before the index")
	}
}
