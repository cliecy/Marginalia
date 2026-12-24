package ai

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"sync"
	"time"

	"marginalia/internal/vault"
)

const (
	maxChatSessions = 128
	chatSessionTTL  = 2 * time.Hour
)

// SessionStore caches per-conversation prompt prefixes and tool transcripts
// in memory so multi-turn chats stay strictly append-only. Keeping earlier
// turns and the system prompt byte-identical preserves LLM prompt caches
// (and Magpie's cache breakpoints) even when notes are edited, switched, or
// updated by applied proposals mid-conversation.
//
// A SessionStore is safe for concurrent use.
type SessionStore struct {
	mu       sync.Mutex
	sessions map[string]*chatSession
}

// NewSessionStore returns an empty SessionStore.
func NewSessionStore() *SessionStore {
	return &SessionStore{sessions: map[string]*chatSession{}}
}

type chatSession struct {
	lastUsed       time.Time
	system         string
	systemTools    bool
	systemDataNote bool
	model          string
	entries        []sessionEntry
}

type sessionEntry struct {
	role string // RoleUser or RoleAssistant
	raw  string // client-supplied content (or emitted text for assistant)

	// User turn fields:
	rendered       string
	scope          string
	path           string
	pathETag       string
	selection      string
	toolsEnabled   bool
	sentMapAfter   bool
	sentNotesAfter map[string]string
	lastPathAfter  string

	// Assistant turn fields:
	// expanded holds the full tool-calling transcript of this turn
	// ([assistant(tool_calls), tool(result), ..., assistant(final)]) so the
	// next user turn can replay the exact cached prefix from the final tool
	// round. Nil when no tools ran on that turn.
	expanded []ToolMessage
}

func (e sessionEntry) clone() sessionEntry {
	cp := e
	if e.sentNotesAfter != nil {
		cp.sentNotesAfter = maps.Clone(e.sentNotesAfter)
	}
	if len(e.expanded) > 0 {
		cp.expanded = cloneToolMessages(e.expanded)
	}
	return cp
}

func cloneToolMessages(src []ToolMessage) []ToolMessage {
	if len(src) == 0 {
		return nil
	}
	out := make([]ToolMessage, len(src))
	for i, m := range src {
		cp := m
		if m.Content != nil {
			s := *m.Content
			cp.Content = &s
		}
		if len(m.ToolCalls) > 0 {
			cp.ToolCalls = append([]ToolCall(nil), m.ToolCalls...)
		}
		out[i] = cp
	}
	return out
}

func (s *SessionStore) snapshot(id string) (chatSession, bool) {
	if s == nil || id == "" {
		return chatSession{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.sessions[id]
	if !ok {
		return chatSession{}, false
	}
	if now().Sub(cur.lastUsed) > chatSessionTTL {
		delete(s.sessions, id)
		return chatSession{}, false
	}
	snap := *cur
	snap.entries = make([]sessionEntry, len(cur.entries))
	for i, e := range cur.entries {
		snap.entries[i] = e.clone()
	}
	return snap, true
}

func (s *SessionStore) save(id string, next chatSession) {
	if s == nil || id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string]*chatSession{}
	}
	t := now()
	next.lastUsed = t
	copied := next
	copied.entries = make([]sessionEntry, len(next.entries))
	for i, e := range next.entries {
		copied.entries[i] = e.clone()
	}
	s.sessions[id] = &copied

	for k, v := range s.sessions {
		if k != id && t.Sub(v.lastUsed) > chatSessionTTL {
			delete(s.sessions, k)
		}
	}
	for len(s.sessions) > maxChatSessions {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range s.sessions {
			if k == id {
				continue
			}
			if oldestKey == "" || v.lastUsed.Before(oldestTime) {
				oldestKey, oldestTime = k, v.lastUsed
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.sessions, oldestKey)
	}
}

// deriveChatSessionID returns a stable session identifier for a chat request:
// the caller's explicit session_id when provided, otherwise a deterministic
// hash of the vault root and opening user message (mirroring Magpie's
// conversationID fallback so stateless REST clients also keep cache affinity).
func deriveChatSessionID(v *vault.Vault, explicit string, filtered []Message) string {
	if id := sanitizeSessionID(explicit); id != "" {
		return id
	}
	for _, m := range filtered {
		if m.Role == RoleUser {
			sum := sha256.Sum256([]byte(v.Root() + "\x00" + m.Content))
			return "marginalia-chat-" + hex.EncodeToString(sum[:16])
		}
	}
	return ""
}

type preparedSession struct {
	sessionID  string
	msgs       []ToolMessage
	buildPlain func() []ToolMessage
	commit     func(finalText string, turnMsgs []ToolMessage, usedTools bool)
}

// prepareChatSession assembles append-only messages for req using req.Sessions
// (when non-nil) so earlier turns and the system prompt stay byte-identical.
func prepareChatSession(v *vault.Vault, budget int, req ChatRequest, scope string, toolsEnabled bool) (preparedSession, error) {
	var openNote *vault.Note
	pathETag := ""
	switch {
	case scope == ScopeNote && req.Path != "":
		var err error
		openNote, err = v.ReadNote(req.Path)
		if err != nil {
			return preparedSession{}, err
		}
		pathETag = openNote.ETag
	case (scope == ScopeVault || scope == ScopeNote) && req.Path != "" && vault.IsNote(req.Path):
		if note, err := v.ReadNote(req.Path); err == nil {
			openNote = note
			pathETag = note.ETag
		}
	}

	filtered := make([]Message, 0, len(req.History))
	for _, m := range req.History {
		if m.Role == RoleUser || m.Role == RoleAssistant {
			filtered = append(filtered, Message{Role: m.Role, Content: m.Content})
		}
	}

	sessionID := deriveChatSessionID(v, req.SessionID, filtered)
	hasDataNote := scope != ScopeNone

	snap, hasSnap := req.Sessions.snapshot(sessionID)

	lastIsUser := len(filtered) > 0 && filtered[len(filtered)-1].Role == RoleUser
	prefixLimit := len(filtered)
	if lastIsUser {
		prefixLimit = len(filtered) - 1
	}

	matchLen := 0
	if hasSnap {
		for matchLen < prefixLimit && matchLen < len(snap.entries) {
			e := snap.entries[matchLen]
			if e.role != filtered[matchLen].Role || e.raw != filtered[matchLen].Content {
				break
			}
			matchLen++
		}
	}

	// Restore vault context state from the last matched user turn.
	priorSentMap := false
	var priorSentNotes map[string]string
	priorLastPath := ""
	for i := matchLen - 1; i >= 0; i-- {
		if snap.entries[i].role == RoleUser {
			priorSentMap = snap.entries[i].sentMapAfter
			priorSentNotes = snap.entries[i].sentNotesAfter
			priorLastPath = snap.entries[i].lastPathAfter
			break
		}
	}

	// Check if the final user turn itself is an identical retry/regenerate.
	var lastEntry sessionEntry
	reuseLast := false
	if lastIsUser {
		lastIdx := len(filtered) - 1
		lastRaw := filtered[lastIdx].Content
		if hasSnap && matchLen == lastIdx && lastIdx < len(snap.entries) {
			e := snap.entries[lastIdx]
			if e.role == RoleUser && e.raw == lastRaw && e.scope == scope &&
				e.path == req.Path && e.pathETag == pathETag &&
				e.selection == req.Selection && e.toolsEnabled == toolsEnabled {
				lastEntry = e
				reuseLast = true
			}
		}
		if !reuseLast {
			ctxRes := buildTurnContext(v, turnContextInput{
				scope:        scope,
				path:         req.Path,
				openNote:     openNote,
				selection:    req.Selection,
				query:        lastRaw,
				budget:       budget,
				toolsEnabled: toolsEnabled,
				sentMap:      priorSentMap,
				sentNotes:    priorSentNotes,
				lastPath:     priorLastPath,
			})
			lastEntry = sessionEntry{
				role:           RoleUser,
				raw:            lastRaw,
				rendered:       attachContext(ctxRes.block, lastRaw),
				scope:          scope,
				path:           req.Path,
				pathETag:       pathETag,
				selection:      req.Selection,
				toolsEnabled:   toolsEnabled,
				sentMapAfter:   ctxRes.sentMap,
				sentNotesAfter: ctxRes.sentNotes,
				lastPathAfter:  ctxRes.lastPath,
			}
		}
	}

	// Freeze the system prompt across turns of the same session when the tool
	// mode and dataNote flag haven't changed (protects against midnight date
	// rollover or external AGENTS.md edits mid-chat).
	system := ""
	if hasSnap && (matchLen > 0 || reuseLast) && snap.system != "" &&
		snap.systemTools == toolsEnabled && snap.systemDataNote == hasDataNote {
		system = snap.system
	} else {
		system = chatSystem(v, scope, toolsEnabled)
	}

	msgs := make([]ToolMessage, 0, len(filtered)+4)
	msgs = append(msgs, textToolMessage(RoleSystem, system))

	baseEntries := make([]sessionEntry, 0, len(filtered)+1)
	replayTools := toolsEnabled && hasSnap && snap.model == req.Model

	for i := 0; i < prefixLimit; i++ {
		if i < matchLen {
			e := snap.entries[i]
			baseEntries = append(baseEntries, e)
			switch e.role {
			case RoleUser:
				msgs = append(msgs, textToolMessage(RoleUser, e.rendered))
			case RoleAssistant:
				if replayTools && len(e.expanded) > 0 {
					msgs = append(msgs, cloneToolMessages(e.expanded)...)
				} else {
					msgs = append(msgs, textToolMessage(RoleAssistant, e.raw))
				}
			}
			continue
		}
		m := filtered[i]
		baseEntries = append(baseEntries, sessionEntry{
			role:     m.Role,
			raw:      m.Content,
			rendered: m.Content,
		})
		msgs = append(msgs, textToolMessage(m.Role, m.Content))
	}

	if lastIsUser {
		msgs = append(msgs, textToolMessage(RoleUser, lastEntry.rendered))
	} else if scope != ScopeNone || req.Selection != "" {
		// Edge case: history has no trailing user message (e.g. empty history
		// with ScopeNote); attach context as a user message.
		query := ""
		if len(filtered) > 0 {
			query = filtered[len(filtered)-1].Content
		}
		ctxRes := buildTurnContext(v, turnContextInput{
			scope:        scope,
			path:         req.Path,
			openNote:     openNote,
			selection:    req.Selection,
			query:        query,
			budget:       budget,
			toolsEnabled: toolsEnabled,
			sentMap:      priorSentMap,
			sentNotes:    priorSentNotes,
			lastPath:     priorLastPath,
		})
		if ctxRes.block != "" {
			msgs = append(msgs, textToolMessage(RoleUser, ctxRes.block))
		}
	}

	// Lazily build plain (non-tool) fallback messages only if the upstream
	// refuses tool definitions on round 0.
	var plainSystem string
	var plainLastEntry sessionEntry
	var plainBuilt bool
	buildPlain := func() []ToolMessage {
		plainBuilt = true
		if !toolsEnabled {
			plainSystem = system
			plainLastEntry = lastEntry
			return cloneToolMessages(msgs)
		}
		if hasSnap && (matchLen > 0 || reuseLast) && snap.system != "" &&
			!snap.systemTools && snap.systemDataNote == hasDataNote {
			plainSystem = snap.system
		} else {
			plainSystem = chatSystem(v, scope, false)
		}
		out := make([]ToolMessage, 0, len(filtered)+2)
		out = append(out, textToolMessage(RoleSystem, plainSystem))
		for _, e := range baseEntries {
			if e.role == RoleUser {
				out = append(out, textToolMessage(RoleUser, e.rendered))
			} else {
				out = append(out, textToolMessage(RoleAssistant, e.raw))
			}
		}
		if lastIsUser {
			lastRaw := filtered[len(filtered)-1].Content
			plainCtx := buildTurnContext(v, turnContextInput{
				scope:        scope,
				path:         req.Path,
				openNote:     openNote,
				selection:    req.Selection,
				query:        lastRaw,
				budget:       budget,
				toolsEnabled: false,
				sentMap:      priorSentMap,
				sentNotes:    priorSentNotes,
				lastPath:     priorLastPath,
			})
			plainLastEntry = sessionEntry{
				role:           RoleUser,
				raw:            lastRaw,
				rendered:       attachContext(plainCtx.block, lastRaw),
				scope:          scope,
				path:           req.Path,
				pathETag:       pathETag,
				selection:      req.Selection,
				toolsEnabled:   false,
				sentMapAfter:   plainCtx.sentMap,
				sentNotesAfter: plainCtx.sentNotes,
				lastPathAfter:  plainCtx.lastPath,
			}
			out = append(out, textToolMessage(RoleUser, plainLastEntry.rendered))
		} else if scope != ScopeNone || req.Selection != "" {
			query := ""
			if len(filtered) > 0 {
				query = filtered[len(filtered)-1].Content
			}
			plainCtx := buildTurnContext(v, turnContextInput{
				scope:        scope,
				path:         req.Path,
				openNote:     openNote,
				selection:    req.Selection,
				query:        query,
				budget:       budget,
				toolsEnabled: false,
				sentMap:      priorSentMap,
				sentNotes:    priorSentNotes,
				lastPath:     priorLastPath,
			})
			if plainCtx.block != "" {
				out = append(out, textToolMessage(RoleUser, plainCtx.block))
			}
		}
		return out
	}

	commit := func(finalText string, turnMsgs []ToolMessage, usedTools bool) {
		if req.Sessions == nil || sessionID == "" || !lastIsUser {
			return
		}
		finalEntries := make([]sessionEntry, 0, len(baseEntries)+2)
		finalEntries = append(finalEntries, baseEntries...)

		usedSys := system
		usedUser := lastEntry
		if !usedTools && plainBuilt {
			usedSys = plainSystem
			usedUser = plainLastEntry
		}
		finalEntries = append(finalEntries, usedUser)

		var expanded []ToolMessage
		if usedTools && len(turnMsgs) > 1 {
			expanded = cloneToolMessages(turnMsgs)
		}
		finalEntries = append(finalEntries, sessionEntry{
			role:     RoleAssistant,
			raw:      finalText,
			expanded: expanded,
		})

		req.Sessions.save(sessionID, chatSession{
			system:         usedSys,
			systemTools:    usedTools,
			systemDataNote: hasDataNote,
			model:          req.Model,
			entries:        finalEntries,
		})
	}

	return preparedSession{
		sessionID:  sessionID,
		msgs:       msgs,
		buildPlain: buildPlain,
		commit:     commit,
	}, nil
}
