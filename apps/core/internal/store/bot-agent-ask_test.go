package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func openAgentAskFixture(t *testing.T, f agentStoreFixture, a AgentRef, id string, wait bool) AskState {
	t.Helper()
	q := AskState{AgentID: a.ID, MessageID: id, State: "open", Wait: wait, Deadline: f.now + 60000, OnExpire: "remind_once"}
	botWrite(t, f.st, func(w *Writer) error {
		base := botEvent(event.MessageAssistant, event.ActorSystem, a.ConversationID+"-thread", f.now, event.MessagePayload{MessageID: id, Content: "Question?"})
		if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{
			ConversationID: a.ConversationID, MessageID: id, Origin: "agent", From: "agent:" + a.ID, Kind: "ask",
			Wait: wait, Deadline: q.Deadline, ExpiresAction: q.OnExpire,
			Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}, {Recipient: "bot:" + a.BotID, Authority: "data", Copy: true}},
		}); err != nil {
			return err
		}
		if err := w.PutAgentAsk(q, 0); err != nil {
			return err
		}
		var err error
		q, err = w.AgentAsk(id)
		return err
	})
	return q
}

func TestBotAgentAskTodoRemovalReason(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	q := openAgentAskFixture(t, f, a, "stop-question", true)
	p := event.BotTodoChangedPayload{TodoID: "ask:" + q.MessageID, Kind: "ask", SourceID: q.MessageID,
		ConversationID: a.ConversationID, MessageID: q.MessageID, Action: "upsert"}
	write := func(w *Writer, p event.BotTodoChangedPayload) error {
		_, err := w.Append(event.New(event.BotTodoChanged, event.ActorSystem, "", p))
		return err
	}
	botWrite(t, f.st, func(w *Writer) error { return write(w, p) })
	for _, bad := range []struct{ kind, action, reason string }{
		{"ask", "remove", "Stopped by user"},
		{"ask", "upsert", event.BotTodoReasonStopped},
		{"blocked_change", "remove", event.BotTodoReasonStopped},
	} {
		invalid := p
		invalid.Kind, invalid.Action, invalid.ReasonCode = bad.kind, bad.action, bad.reason
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return write(w, invalid) })
	}
	p.Action, p.ReasonCode = "remove", event.BotTodoReasonStopped
	q.State = "closed"
	evs := botWrite(t, f.st, func(w *Writer) error {
		if err := w.PutAgentAsk(q, q.Version); err != nil {
			return err
		}
		return write(w, p)
	})
	public, err := f.st.EventsSince(t.Context(), evs[0].Seq-1, 10)
	if err != nil || len(public) != 1 || public[0].Type != event.BotTodoChanged {
		t.Fatalf("expected one public todo removal: %+v %v", public, err)
	}
	var got event.BotTodoChangedPayload
	if err := public[0].Decode(&got); err != nil || got != p {
		t.Fatalf("stop code did not survive public replay: %+v %v", got, err)
	}
}

func agentAskLink(id string, notice, remind bool) json.RawMessage {
	flags, _ := json.Marshal(map[string]any{"agent_ask_id": id, "agent_ask_notice": notice, "agent_ask_remind": remind})
	return flags
}

func botAnswerFixture(a AgentRef, askID, id string) event.BotMessageRoutedPayload {
	return event.BotMessageRoutedPayload{ConversationID: a.ConversationID, MessageID: id, From: "bot:" + a.BotID, Origin: "bot", Kind: "chat",
		Delivery: "piggyback", Refs: []string{askID}, Flags: agentAskLink(askID, false, false),
		Routes: []event.BotRoute{{Recipient: "agent:" + a.ID, Authority: "data"}}}
}

func TestBotAgentsAskBotAnswerScopeAndIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newAgentStoreFixtureAt(t, path)
	a := f.start(t, f.task(t, "p", "a", true))
	other := f.start(t, f.task(t, "p", "b", true))
	foreign, _ := botConv(t, f.st, "other")
	_, main := botConv(t, f.st, "p")
	ask := openAgentAskFixture(t, f, a, "question", true)
	otherAsk := openAgentAskFixture(t, f, a, "unrelated-question", false)
	botWrite(t, f.st, func(w *Writer) error {
		if _, err := appendAskWakeFixture(w, main, "wake", ask.MessageID, ask.MessageID, f.now+1, false); err != nil {
			return err
		}
		const id = "inbound-report"
		_, _, err := w.AppendBotMessage(botAssistant(a.ConversationID+"-thread", id, "Report", f.now), event.BotMessageRoutedPayload{
			ConversationID: a.ConversationID, MessageID: id, From: "agent:" + a.ID, Origin: "agent", Kind: "report",
			Routes: []event.BotRoute{{Recipient: "bot:" + a.BotID, Authority: "data"}},
		})
		return err
	})
	for _, tc := range []struct {
		name   string
		change func(*event.BotMessageRoutedPayload)
		at     int64
		want   error
	}{
		{"foreign-bot", func(p *event.BotMessageRoutedPayload) { p.From = "bot:" + foreign.ID }, 0, ErrBotConflict},
		{"other-child", func(p *event.BotMessageRoutedPayload) {
			p.ConversationID = other.ConversationID
			p.Routes[0].Recipient = "agent:" + other.ID
		}, 0, ErrBotConflict},
		{"extra-actual-recipient", func(p *event.BotMessageRoutedPayload) {
			p.Routes = append(p.Routes, event.BotRoute{Recipient: "user", Authority: "data"})
		}, 0, ErrBotConflict},
		{"user-only", func(p *event.BotMessageRoutedPayload) { p.Routes[0].Recipient = "user" }, 0, ErrBotConflict},
		{"instruction", func(p *event.BotMessageRoutedPayload) { p.Routes[0].Authority = "instruction" }, 0, ErrBotConflict},
		{"missing-flag", func(p *event.BotMessageRoutedPayload) { p.Flags = nil }, 0, ErrBotConflict},
		{"wrong-ask-ref", func(p *event.BotMessageRoutedPayload) { p.Refs = []string{otherAsk.MessageID} }, 0, ErrBotConflict},
		{"reply-to-real-message", func(p *event.BotMessageRoutedPayload) { p.ReplyToID = "inbound-report" }, 0, ErrBotConflict},
		{"reply-to-copy", func(p *event.BotMessageRoutedPayload) { p.ReplyToID = ask.MessageID }, 0, ErrNotFound},
		{"deadline", func(*event.BotMessageRoutedPayload) {}, ask.Deadline, ErrBotConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := botAnswerFixture(a, ask.MessageID, tc.name)
			tc.change(&p)
			agentWriteError(t, f.st, tc.want, func(w *Writer) error {
				if _, _, err := w.AppendBotMessage(botAssistant(p.ConversationID+"-thread", p.MessageID, "answer", max(tc.at, f.now+1)), p); err != nil {
					return err
				}
				q := ask
				q.State, q.AnswerMessageID = "answered", p.MessageID
				return w.PutAgentAsk(q, ask.Version)
			})
			if got, err := f.st.AgentAsk(t.Context(), ask.MessageID); err != nil || got != ask {
				t.Fatalf("rejected answer changed ask: %+v %v", got, err)
			}
		})
	}
	p := botAnswerFixture(a, ask.MessageID, "owner-bot-answer")
	q := ask
	q.State, q.AnswerMessageID, q.AnswerSender = "answered", p.MessageID, "forged-sender"
	evs := botWrite(t, f.st, func(w *Writer) error {
		if _, _, err := w.AppendBotMessage(botAssistant(a.ConversationID+"-thread", p.MessageID, "answer", f.now+1), p); err != nil {
			return err
		}
		if _, err := w.appendAgentFact(event.BotAgentAskPut, "", 0, agentChange[AskState]{q, ask.Version}); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("direct forged ask fact: %v", err)
		}
		return w.PutAgentAsk(q, ask.Version)
	})
	if ev := evs[len(evs)-1]; ev.Type != event.BotAgentAskPut || strings.Contains(string(ev.Payload), q.AnswerSender) {
		t.Fatalf("caller-supplied identity entered the audit event: %+v", ev)
	}
	st := messagingStoreReopen(t, f.st, path)
	if got, err := st.AgentAsk(t.Context(), ask.MessageID); err != nil || got.State != "answered" || got.AnswerMessageID != p.MessageID || got.AnswerSender != p.From || got.TerminalSeq != got.Version {
		t.Fatalf("wrong durable answer: %+v %v", got, err)
	}
	if rows, err := st.BotMessageRoutes(t.Context(), "wake"); err != nil || len(rows) != 1 || rows[0].ProcessedAt == 0 || rows[0].Receipt.State != "sending" || rows[0].Receipt.ReadAt != 0 {
		t.Fatalf("answer did not consume the wake without receipt changes: %+v %v", rows, err)
	}
}

func TestBotAgentsAskUserAndBotRace(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	ask := openAgentAskFixture(t, f, a, "question", true)
	start := make(chan struct{})
	type outcome struct {
		id, sender string
		err        error
	}
	out := make(chan outcome, 2)
	for _, fromBot := range []bool{false, true} {
		go func() {
			<-start
			id := "user-answer"
			p := event.BotMessageRoutedPayload{ConversationID: a.ConversationID, MessageID: id, From: "user", Origin: "user", Kind: "chat", ReplyToID: ask.MessageID,
				Delivery: "queue", Routes: []event.BotRoute{{Recipient: "agent:" + a.ID, Authority: "instruction"}}}
			base := botMessage(a.ConversationID+"-thread", id, "answer", f.now+1)
			if fromBot {
				id = "bot-answer"
				p = botAnswerFixture(a, ask.MessageID, id)
				base = botAssistant(a.ConversationID+"-thread", id, "answer", f.now+1)
			}
			_, _, err := f.st.Write(t.Context(), func(w *Writer) error {
				if _, _, err := w.AppendBotMessage(base, p); err != nil {
					return err
				}
				q := ask
				q.State, q.AnswerMessageID = "answered", id
				return w.PutAgentAsk(q, ask.Version)
			})
			out <- outcome{id, p.From, err}
		}()
	}
	close(start)
	winner, loser := <-out, <-out
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || !errors.Is(loser.err, ErrBotConflict) {
		t.Fatalf("expected exactly one winner: %+v %+v", winner, loser)
	}
	if got, err := f.st.AgentAsk(t.Context(), ask.MessageID); err != nil || got.AnswerMessageID != winner.id || got.AnswerSender != winner.sender {
		t.Fatalf("ask does not reflect the winner: %+v %v", got, err)
	}
	if rows, err := f.st.BotMessageRoutes(t.Context(), loser.id); err != nil || len(rows) != 0 {
		t.Fatalf("losing answer leaked a message: %+v %v", rows, err)
	}
}

func appendAskWakeFixture(w *Writer, c Conversation, id, question, ref string, at int64, remind bool) (int64, error) {
	base := botEvent(event.MessageAssistant, event.ActorSystem, c.ThreadID, at, event.MessagePayload{MessageID: id, Content: "Ask notice"})
	seq, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{
		ConversationID: c.ID, MessageID: id, From: "system", Origin: "system", Kind: "info", Urgent: true,
		Refs: []string{ref}, Flags: agentAskLink(question, true, remind), Routes: []event.BotRoute{{Recipient: "bot:" + c.BotID, Authority: "data"}},
	})
	return seq, err
}

func TestBotAgentsAskTerminalWakeAndClaimOrdering(t *testing.T) {
	for _, order := range []string{"terminal-first", "claim-first", "processed-first"} {
		t.Run(order, func(t *testing.T) {
			f := newAgentStoreFixture(t)
			a := f.start(t, f.task(t, "p", "a", true))
			bot, main := botConv(t, f.st, "p")
			_, foreign := botConv(t, f.st, "other")
			ask := openAgentAskFixture(t, f, a, "question", true)
			unrelated := openAgentAskFixture(t, f, a, "unrelated-question", false)
			recipient := "bot:" + a.BotID
			var seq, reminderSeq int64
			botWrite(t, f.st, func(w *Writer) error {
				var err error
				seq, err = appendAskWakeFixture(w, main, "wake", ask.MessageID, ask.MessageID, f.now+1, false)
				if err != nil {
					return err
				}
				for _, pair := range [][3]string{{"unrelated-wake", unrelated.MessageID, unrelated.MessageID}, {"mismatched-wake", ask.MessageID, unrelated.MessageID}} {
					if _, err := appendAskWakeFixture(w, main, pair[0], pair[1], pair[2], f.now+1, false); err != nil {
						return err
					}
				}
				child, err := w.Conversation(a.ConversationID)
				if err != nil {
					return err
				}
				if _, err := appendAskWakeFixture(w, child, "child-wake", ask.MessageID, ask.MessageID, f.now+1, false); err != nil {
					return err
				}
				if _, _, err := w.AppendBotMessage(botMessage(foreign.ThreadID, "foreign-ref", "reference", f.now), event.BotMessageRoutedPayload{
					ConversationID: foreign.ID, MessageID: "foreign-ref", From: "user", Origin: "user", Kind: "chat",
					Routes: []event.BotRoute{{Recipient: "bot:" + foreign.BotID, Authority: "instruction"}},
				}); err != nil {
					return err
				}
				if _, err := appendAskWakeFixture(w, foreign, "foreign-wake", ask.MessageID, "foreign-ref", f.now+1, false); err != nil {
					return err
				}
				return w.RecordBotReceipt("wake", recipient, "delivered", "", false, f.now+2)
			})
			claim := func(id string, seq int64) func(*Writer) error {
				return func(w *Writer) error {
					n, err := w.NextBotTurnNo(main.ID)
					if err != nil {
						return err
					}
					inputs, _ := json.Marshal([]any{map[string]any{"id": id, "seq": seq}})
					if order == "terminal-first" {
						inputs, _ = json.Marshal([]string{id})
					}
					_, err = w.Append(botEvent(event.BotTurnStarted, event.ActorSystem, main.ThreadID, f.now+3, event.BotTurnStartedPayload{
						ConversationID: main.ID, BotID: bot.ID, Mode: "chat", TurnNo: n, InputSeq: seq, Inputs: inputs, PermVersion: bot.PermVersion, BindingVersion: "binding",
					}))
					return err
				}
			}
			finishClaim := func(w *Writer) error {
				_, err := w.Append(botEvent(event.BotTurnFinished, event.ActorSystem, main.ThreadID, f.now+4, event.BotTurnStatePayload{
					ConversationID: main.ID, BotID: bot.ID, TurnNo: 1, State: "done",
				}))
				return err
			}
			if order != "terminal-first" {
				botWrite(t, f.st, claim("wake", seq))
			}
			if order == "processed-first" {
				botWrite(t, f.st, func(w *Writer) error {
					if err := finishClaim(w); err != nil {
						return err
					}
					if err := w.RecordBotReceipt("wake", recipient, "read", "", false, f.now+4); err != nil {
						return err
					}
					_, err := w.Append(botEvent(event.BotInboxProcessed, event.ActorSystem, "", f.now+4, event.BotInboxProcessedPayload{Recipient: recipient, MessageIDs: []string{"wake"}}))
					return err
				})
			}
			route := func(id string) BotInboxEntry {
				t.Helper()
				rows, err := f.st.BotMessageRoutes(t.Context(), id)
				if err != nil || len(rows) != 1 {
					t.Fatalf("route %s: %+v %v", id, rows, err)
				}
				return rows[0]
			}
			before := route("wake")
			cursor, unread, err := f.st.BotReadCursor(t.Context(), main.ID, recipient)
			if err != nil {
				t.Fatal(err)
			}
			terminal := ask
			terminal.State = "closed"
			if order == "terminal-first" {
				terminal.State = "expired"
			}
			end := func(w *Writer) error {
				_, err := w.appendAgentFact(event.BotAgentAskPut, "", ask.Deadline, agentChange[AskState]{terminal, ask.Version})
				return err
			}
			aborted := errors.New("abort terminal transaction")
			agentWriteError(t, f.st, aborted, func(w *Writer) error {
				if err := end(w); err != nil {
					return err
				}
				return aborted
			})
			if got, err := f.st.AgentAsk(t.Context(), ask.MessageID); err != nil || got != ask || route("wake") != before {
				t.Fatalf("rollback leaked terminal state or consumption: %+v %v", got, err)
			}
			var evs []event.Event
			if order == "terminal-first" {
				// Queue a claim from the now-stale scan while the terminal writer
				// still holds the transaction. The claim must recheck at commit.
				projected, release := make(chan struct{}), make(chan struct{})
				endErr, claimErr := make(chan error, 1), make(chan error, 1)
				go func() {
					var err error
					evs, _, err = f.st.Write(t.Context(), func(w *Writer) error {
						err := end(w)
						close(projected)
						<-release
						return err
					})
					endErr <- err
				}()
				<-projected
				go func() {
					_, _, err := f.st.Write(t.Context(), claim("wake", seq))
					claimErr <- err
				}()
				close(release)
				endResult, claimResult := <-endErr, <-claimErr
				if endResult != nil || !errors.Is(claimResult, ErrBotConflict) {
					t.Fatalf("terminal should defeat stale claim: terminal=%v claim=%v", endResult, claimResult)
				}
			} else {
				evs = botWrite(t, f.st, end)
			}
			if len(evs) != 1 || evs[0].Type != event.BotAgentAskPut {
				t.Fatalf("terminal fact emitted another event: %+v", evs)
			}
			wantProcessedAt := before.ProcessedAt
			if wantProcessedAt == 0 {
				wantProcessedAt = ask.Deadline
			}
			if got := route("wake"); got.ProcessedAt != wantProcessedAt || got.Receipt != before.Receipt {
				t.Fatalf("terminal consumption changed receipt or processing evidence: before=%+v after=%+v", before, got)
			}
			if c, u, err := f.st.BotReadCursor(t.Context(), main.ID, recipient); err != nil || c != cursor || u != unread {
				t.Fatalf("terminal fact changed read cursor/count: %d %d %v", c, u, err)
			}
			for _, id := range []string{"unrelated-wake", "mismatched-wake", "foreign-wake", "child-wake"} {
				if got := route(id); got.ProcessedAt != 0 {
					t.Fatalf("terminal fact consumed %s: %+v", id, got)
				}
			}
			if pending, err := f.st.BotInbox(t.Context(), recipient, 0, -1); err != nil || slices.ContainsFunc(pending, func(r BotInboxEntry) bool { return r.MessageID == "wake" }) {
				t.Fatalf("terminal wake is still pending: %+v %v", pending, err)
			}
			if order == "claim-first" {
				if got, err := f.st.ActiveBotTurn(t.Context(), bot.ID); err != nil || got.TurnNo != 1 || got.State != "started" {
					t.Fatalf("terminal fact rewrote committed claim: %+v %v", got, err)
				}
				botWrite(t, f.st, finishClaim)
			}
			agentWriteError(t, f.st, ErrBotConflict, claim("wake", seq))
			if order != "terminal-first" {
				return
			}
			botWrite(t, f.st, func(w *Writer) error {
				var err error
				reminderSeq, err = appendAskWakeFixture(w, main, "expiry-reminder", ask.MessageID, ask.MessageID, ask.Deadline, true)
				if err != nil {
					return err
				}
				return w.RecordBotReceipt("expiry-reminder", recipient, "delivered", "", false, ask.Deadline)
			})
			if got := route("expiry-reminder"); got.ProcessedAt != 0 {
				t.Fatalf("expiry reminder inherited terminal wake consumption: %+v", got)
			}
			botWrite(t, f.st, claim("expiry-reminder", reminderSeq))
		})
	}
}
