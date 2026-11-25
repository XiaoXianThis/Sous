package store

import (
	"context"
	"errors"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func TestBotReceiptIsolationAndReplyLink(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	botWrite(t, st, (*Writer).EnableBotChat)
	_, c := botConv(t, st, "")
	var askSeq int64
	botWrite(t, st, func(w *Writer) error {
		var err error
		askSeq, _, err = w.AppendBotMessage(botAssistant(c.ThreadID, "question", "What now?", 100), event.BotMessageRoutedPayload{
			ConversationID: c.ID, MessageID: "question", From: "bot:sup", Origin: "bot", Kind: "ask", Deadline: 300, ExpiresAction: "close",
			Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}},
		})
		return err
	})
	if _, unread, err := st.BotReadCursor(ctx, c.ID, "user"); err != nil || unread != 1 {
		t.Fatalf("unread before delivery: %v %v", unread, err)
	}
	botWrite(t, st, func(w *Writer) error {
		return w.MarkBotConversationRead(c.ID, askSeq, 110)
	})
	if seq, unread, err := st.BotReadCursor(ctx, c.ID, "user"); err != nil || unread != 0 || seq != askSeq {
		t.Fatalf("unread after read: %v %v %v", seq, unread, err)
	}
	appendReply := func(id, replyTo string) error {
		_, _, err := st.Write(ctx, func(w *Writer) error {
			_, _, err := w.AppendBotMessage(botMessage(c.ThreadID, id, "Answer", 120), event.BotMessageRoutedPayload{
				ConversationID: c.ID, MessageID: id, From: "user", Origin: "user", Kind: "chat", Refs: []string{"question"}, ReplyToID: replyTo,
				Routes: []event.BotRoute{{Recipient: "bot:sup", Authority: "instruction"}},
			})
			return err
		})
		return err
	}
	if err := appendReply("ref-only", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Write(ctx, func(w *Writer) error {
		return w.RecordBotReceipt("question", "user", "replied", "ref-only", false, 130)
	}); !errors.Is(err, ErrBotConflict) {
		t.Fatalf("ordinary ref advanced receipt: %v", err)
	}
	if err := appendReply("answer", "question"); err != nil {
		t.Fatal(err)
	}
	botWrite(t, st, func(w *Writer) error {
		return w.RecordBotReceipt("question", "user", "replied", "answer", false, 130)
	})
	if evs := botWrite(t, st, func(w *Writer) error {
		return w.RecordBotReceipt("question", "user", "delivered", "", false, 140)
	}); len(evs) != 0 {
		t.Fatalf("stale receipt broadcast: %+v", evs)
	}
	if r, err := st.BotMessageRoutes(ctx, "question"); err != nil || len(r) != 1 || r[0].Receipt.ReplyMessageID != "answer" ||
		r[0].Receipt.ReadAt != 110 || r[0].Receipt.RepliedAt != 130 || r[0].Receipt.State != "replied" {
		t.Fatalf("bad final receipt: %+v %v", r, err)
	}
	if r, err := st.BotMessageRoutes(ctx, "answer"); err != nil || len(r) != 1 || r[0].Receipt.State != "sending" {
		t.Fatalf("owner read affected a different recipient: %+v %v", r, err)
	}
}

func TestBotCopyHasNoReceiptAndSystemCannotLabelInstructions(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	botAppend(t, st, botProject("p"))
	botWrite(t, st, (*Writer).EnableBotChat)
	b, c := botConv(t, st, "p")
	botAppend(t, st, botThread("agent-thread", event.KindBotAgent, "p", "", 101),
		botEvent(event.BotConversationPut, event.ActorSystem, "agent-thread", 102, event.BotConversationPutPayload{
			ConversationID: "agent-conversation", BotID: b.ID, Kind: "agent", ParentID: c.ID, SubjectID: "task", Members: []string{"agent:real-session"},
		}))
	botWrite(t, st, func(w *Writer) error {
		_, _, err := w.AppendBotMessage(botMessage("agent-thread", "direct", "user input", 103), event.BotMessageRoutedPayload{
			ConversationID: "agent-conversation", MessageID: "direct", From: "user", Origin: "user", Kind: "chat",
			Routes: []event.BotRoute{{Recipient: "agent:real-session", Authority: "instruction"}, {Recipient: "bot:" + b.ID, Authority: "data", Copy: true}},
		})
		return err
	})
	if routes, err := st.BotMessageRoutes(ctx, "direct"); err != nil || len(routes) != 2 || routes[0].Receipt.State != "sending" ||
		!routes[1].Copy || routes[1].Receipt.State != "" || routes[1].Receipt.Authority != "data" {
		t.Fatalf("wrong direct/copy routes: %+v %v", routes, err)
	}
	if _, _, err := st.Write(ctx, func(w *Writer) error {
		return w.RecordBotReceipt("direct", "bot:"+b.ID, "read", "", false, 104)
	}); !errors.Is(err, ErrBotConflict) {
		t.Fatalf("copy became a receipt: %v", err)
	}
	if _, _, err := st.Write(ctx, func(w *Writer) error {
		_, _, err := w.AppendBotMessage(botAssistant(c.ThreadID, "fake", "report", 105), event.BotMessageRoutedPayload{
			ConversationID: c.ID, MessageID: "fake", From: "system", Origin: "system", Kind: "report",
			Routes: []event.BotRoute{{Recipient: "bot:" + b.ID, Authority: "instruction"}},
		})
		return err
	}); !errors.Is(err, ErrBotConflict) {
		t.Fatalf("system report became an instruction: %v", err)
	}
}
