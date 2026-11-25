package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// The supervisor sees a thread's older messages only as a summary
// (long-main-thread); these tools read the originals back.

const (
	searchLimit  = 10
	snippetRunes = 160
	readMax      = 20
	readRunes    = 6000 // a long message is cut here; read it alone for more
)

// ThreadSearch finds earlier messages of the conversation.
type ThreadSearch struct{ Log *eventlog.Log }

func (ThreadSearch) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name: "thread_search",
		Description: "在这条对话以前的消息里搜索（包括已经折叠进摘要的原文），返回编号、时间和片段。" +
			"需要更早的原话、数字、链接或细节时用；再用 thread_read 按编号读全文。scope=all 在所有对话里搜（只在主线可用）。",
		Schema: json.RawMessage(`{"type":"object","properties":{
			"query":{"type":"string","description":"关键词，几个词用空格隔开"},
			"limit":{"type":"integer","description":"最多返回几条，默认 10"},
			"scope":{"type":"string","enum":["thread","all"]},
            "thread":{"type":"string","description":"会议的 id（会议纪要里写着）；不填就是当前对话"}
		},"required":["query"]}`),
	}
}

func (t ThreadSearch) Call(ctx context.Context, raw json.RawMessage) (string, error) {
	if TurnFrom(ctx).Bot != nil || t.Log.Store.BotChatEnabled() {
		return callBotThread(ctx, t.Log, "thread_search", raw)
	}
	var a struct {
		Query  string
		Limit  int
		Scope  string
		Thread string
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	turn := TurnFrom(ctx)
	thread := turn.ThreadID
	if a.Thread != "" {
		var err error
		thread, err = meetingThread(ctx, t.Log.Store, turn.ThreadID, a.Thread)
		if err != nil {
			return "", err
		}
	}
	if a.Scope == "all" && a.Thread == "" {
		if turn.ThreadID != turn.MainThreadID {
			return "", errors.New("scope=all 只能在主线里用")
		}
		thread = ""
	}
	if a.Limit <= 0 || a.Limit > searchLimit {
		a.Limit = searchLimit
	}
	hits, err := t.Log.Store.SearchMessages(ctx, thread, a.Query, a.Limit)
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "没有找到相关的消息。", nil
	}
	lines := make([]string, len(hits))
	for i, h := range hits {
		line := formatMessage(h.Message, snippet(h.Content, a.Query))
		if thread == "" && h.ThreadID != turn.ThreadID {
			line += "（另一条对话）"
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n"), nil
}

// ThreadRead reads earlier messages of the conversation in full.
type ThreadRead struct{ Log *eventlog.Log }

func (ThreadRead) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "thread_read",
		Description: "按编号读这条对话里某条消息的全文，以及它前后的几条消息。编号来自摘要里的 [#数字] 或 thread_search 的结果。",
		Schema: json.RawMessage(`{"type":"object","properties":{
			"seq":{"type":"integer","description":"消息编号"},
			"before":{"type":"integer","description":"再读它前面几条，默认 3"},
			"after":{"type":"integer","description":"再读它后面几条，默认 3"},
            "thread":{"type":"string","description":"会议的 id（会议纪要里写着）；不填就是当前对话"}
		},"required":["seq"]}`),
	}
}

func (t ThreadRead) Call(ctx context.Context, raw json.RawMessage) (string, error) {
	if TurnFrom(ctx).Bot != nil || t.Log.Store.BotChatEnabled() {
		return callBotThread(ctx, t.Log, "thread_read", raw)
	}
	var a struct {
		Thread string
		Seq    int64
		Before *int
		After  *int
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	before, after := 3, 3
	if a.Before != nil {
		before = max(0, *a.Before)
	}
	if a.After != nil {
		after = max(0, *a.After)
	}
	for before+after+1 > readMax {
		if before > after {
			before--
		} else {
			after--
		}
	}
	turn := TurnFrom(ctx)
	thread, err := meetingThread(ctx, t.Log.Store, turn.ThreadID, a.Thread)
	if err != nil {
		return "", err
	}
	msgs, err := t.Log.Store.MessagesAround(ctx, thread, a.Seq, before, after)
	if errors.Is(err, store.ErrNotFound) && a.Thread == "" && turn.ThreadID == turn.MainThreadID {
		// From thread_search with scope=all: read it in its own thread.
		if m, err2 := t.Log.Store.MessageBySeq(ctx, a.Seq); err2 == nil {
			msgs, err = t.Log.Store.MessagesAround(ctx, m.ThreadID, a.Seq, before, after)
		}
	}
	if errors.Is(err, store.ErrNotFound) {
		return "", fmt.Errorf("这条对话里没有编号 #%d 的消息", a.Seq)
	}
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, m := range msgs {
		if m.Kind == event.KindSilent {
			continue
		}
		text := m.Content
		limit := readRunes
		if m.Seq != a.Seq {
			limit = readRunes / 4
		}
		if r := []rune(text); len(r) > limit {
			text = string(r[:limit]) + fmt.Sprintf("……（后面还有 %d 字", len(r)-limit)
			if m.Seq != a.Seq {
				text += "，单独读这一条看全文）"
			} else {
				text += "）"
			}
		}
		b.WriteString(formatMessage(m, text))
		b.WriteString("\n\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func formatMessage(m store.Message, text string) string {
	who := "用户"
	switch {
	case m.Role == "assistant":
		who = "主管"
	case m.Kind == event.KindTrigger:
		who = "系统"
	}
	return fmt.Sprintf("[#%d] %s %s：%s", m.Seq, time.UnixMilli(m.CreatedAt).Format("2006-01-02 15:04"), who, text)
}

// snippet is the part of s around the first query word it contains.
func snippet(s, query string) string {
	r := []rune(s)
	if len(r) <= snippetRunes {
		return s
	}
	at := 0
	lower := strings.ToLower(s)
	for _, w := range strings.Fields(strings.ToLower(query)) {
		if i := strings.Index(lower, w); i >= 0 {
			at = len([]rune(lower[:i]))
			break
		}
	}
	start := max(0, at-snippetRunes/3)
	end := min(len(r), start+snippetRunes)
	out := string(r[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(r) {
		out += "…"
	}
	return out
}

func callBotThread(ctx context.Context, log *eventlog.Log, name string, raw json.RawMessage) (out string, err error) {
	_, err = log.Write(ctx, func(w *store.Writer) error {
		if _, err := BotTool(ctx, log.Store, w, name); err != nil {
			return err
		}
		out, err = BotThread(ctx, w, name, raw, true)
		return err
	})
	return out, err
}

// BotThread resolves IDs against this bot's authorized conversation set. A
// tool result is still data even when the original was a user instruction.
func BotThread(ctx context.Context, w *store.Writer, name string, raw json.RawMessage, execute bool) (string, error) {
	b := TurnFrom(ctx).Bot
	if b == nil || w == nil || !b.Perms.AllowsTool(b.Policy.Mode, name) {
		return "", botchat.ErrDenied
	}
	role := botchat.RoleLead
	if b.Policy.BotID == botchat.SupervisorID {
		role = botchat.RoleSupervisor
	}
	a, err := botchat.ParseTool(role, b.Policy.Mode, name, raw, time.Time{})
	if err != nil {
		return "", err
	}
	switch a := a.(type) {
	case *botchat.ThreadSearchArgs:
		if a.ConversationID != "" {
			if _, err := botReadableConversation(w, *b, a.ConversationID); err != nil {
				return "", err
			}
		}
		if !botchat.CanRead(b.Perms, botchat.ReadTarget{Kind: botchat.ReadConversation, BotID: b.Policy.BotID, ProjectID: b.Policy.ProjectID, Visible: true}) {
			return "", botchat.ErrDenied
		}
		if !execute {
			return "", nil
		}
		return botThreadSearch(ctx, w, *b, *a)
	case *botchat.ThreadReadArgs:
		id := a.ConversationID
		if id == "" {
			id = b.ConversationID
		}
		c, err := botReadableConversation(w, *b, id)
		if err != nil {
			return "", err
		}
		anchor, err := w.ResolveMessage(c.ID, a.MessageID)
		if err != nil || anchor.Kind == event.KindSilent {
			return "", store.ErrNotFound
		}
		if !execute {
			return "", nil
		}
		return botThreadRead(ctx, w, c, anchor, *a)
	}
	return "", botchat.ErrDenied
}

func botReadableConversation(w *store.Writer, b BotTurn, id string) (store.Conversation, error) {
	c, err := w.Conversation(id)
	if err != nil || !botchat.CanRead(b.Perms, botchat.ReadTarget{Kind: botchat.ReadConversation, BotID: c.BotID, ProjectID: b.Policy.ProjectID, Visible: c.BotID == b.Policy.BotID}) {
		return c, store.ErrNotFound
	}
	return c, nil
}

const botTimeline = `WITH visible AS (SELECT id,thread_id FROM conversations WHERE bot_id=? AND (?='' OR id=?)), parts AS (
	SELECT id,thread_id,2147483647 AS part,NULL AS cutoff FROM visible
	UNION ALL SELECT v.id,p.thread_id,p.position,p.cutoff_seq FROM visible v JOIN conversation_legacy_parts p ON p.conversation_id=v.id
) `

func botThreadSearch(ctx context.Context, w *store.Writer, b BotTurn, a botchat.ThreadSearchArgs) (string, error) {
	match, terms := botSearchPredicate("COALESCE(root.content,m.content)", a.Query)
	args := append([]any{b.Policy.BotID, a.ConversationID, a.ConversationID, event.KindSilent}, terms...)
	rows, err := w.Tx().QueryContext(ctx, botTimeline+`SELECT p.id,m.id,m.event_seq,COALESCE(root.content,m.content)
	 FROM parts p JOIN messages m ON p.thread_id=m.thread_id LEFT JOIN messages root ON root.id=m.original_message_id
	 WHERE (p.cutoff IS NULL OR m.event_seq<=p.cutoff) AND m.kind<>? AND `+match+` ORDER BY m.event_seq DESC,m.id LIMIT ?`,
		append(args, a.Limit)...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type hit struct {
		ConversationID string `json:"conversation_id"`
		MessageID      string `json:"message_id"`
		Seq            int64  `json:"seq"`
		Snippet        string `json:"snippet"`
	}
	hits := []hit{}
	for rows.Next() {
		var h hit
		if err := rows.Scan(&h.ConversationID, &h.MessageID, &h.Seq, &h.Snippet); err != nil {
			return "", err
		}
		h.Snippet = snippet(h.Snippet, a.Query)
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return botJSON(map[string]any{"hits": hits})
}

func botThreadRead(ctx context.Context, w *store.Writer, c store.Conversation, anchor store.ConversationMessage, a botchat.ThreadReadArgs) (string, error) {
	before, err := botNeighborIDs(ctx, w, c, anchor.Position, a.Before, true)
	if err != nil {
		return "", err
	}
	after, err := botNeighborIDs(ctx, w, c, anchor.Position, a.After, false)
	if err != nil {
		return "", err
	}
	type message struct {
		MessageID string `json:"message_id"`
		From      string `json:"from"`
		Body      string `json:"body"`
		Seq       int64  `json:"seq"`
		Legacy    bool   `json:"legacy"`
	}
	out := make([]message, 0, 1+len(before)+len(after))
	for _, id := range append(append(before, anchor.ID), after...) {
		m := anchor
		limit := readRunes
		if id != anchor.ID {
			m, err = w.ResolveMessage(c.ID, id)
			if err != nil {
				return "", err
			}
			limit = readRunes / 4
		}
		body := m.Content
		if r := []rune(body); len(r) > limit {
			body = string(r[:limit]) + "…"
		}
		out = append(out, message{m.ID, m.From, body, m.Seq, m.Legacy})
	}
	return botJSON(map[string]any{"messages": out})
}

func botNeighborIDs(ctx context.Context, w *store.Writer, c store.Conversation, from store.ConversationPosition, limit int, before bool) ([]string, error) {
	if limit == 0 {
		return nil, nil
	}
	cmp, order := ">", "ASC"
	if before {
		cmp, order = "<", "DESC"
	}
	rows, err := w.Tx().QueryContext(ctx, botTimeline+`SELECT m.id FROM parts p JOIN messages m ON p.thread_id=m.thread_id
	 WHERE (p.cutoff IS NULL OR m.event_seq<=p.cutoff) AND m.kind<>? AND (p.part,m.event_seq)`+cmp+`(?,?)
	 ORDER BY p.part `+order+`,m.event_seq `+order+` LIMIT ?`, c.BotID, c.ID, c.ID, event.KindSilent, from.Part, from.Seq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if before {
		slices.Reverse(ids)
	}
	return ids, rows.Err()
}

// column is an internal SQL expression; query terms are always bound values.
func botSearchPredicate(column, query string) (string, []any) {
	terms := strings.Fields(strings.ToLower(query))
	var tests []string
	var args []any
	for _, term := range terms {
		tests = append(tests, "instr(lower("+column+"),?)>0")
		args = append(args, term)
		if len(tests) == 48 {
			break
		}
	}
	return "(" + strings.Join(tests, " OR ") + ")", args
}

func botJSON(v any) (string, error) {
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false) // the bot loop wraps the tool result as data
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

func meetingThread(ctx context.Context, st *store.Store, current, requested string) (string, error) {
	if requested == "" || requested == current {
		return current, nil
	}
	ok, err := st.LinkedMeeting(ctx, current, requested)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("只能读这个对话里纪要提到的会议")
	}
	return requested, nil
}
