package autowork

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const recoveryFixtureBody = "fixture-private-body"

func appendRecoveryInput(w *store.Writer, ref store.AgentRef, thread, id string) error {
	_, _, err := w.AppendBotMessage(event.New(event.MessageUser, event.ActorUser, thread, event.MessagePayload{
		MessageID: id, Content: recoveryFixtureBody,
	}), event.BotMessageRoutedPayload{
		ConversationID: ref.ConversationID, MessageID: id, From: "user", Origin: "user", Kind: "chat", Delivery: "queue",
		Routes: []event.BotRoute{{Recipient: "agent:" + ref.ID, Authority: "instruction"}},
	})
	return err
}

func TestSealRecoveryPromptSQLite(t *testing.T) {
	for _, mode := range []RecoverySessionMode{RecoveryLoad, RecoveryReattach, RecoveryBrief} {
		t.Run(string(mode), func(t *testing.T) {
			f := newBotWorkFixture(t)
			ids := []string{"input-a", "input-b"}
			old := interruptedAgentWithInbox(t, f, func(w *store.Writer, ref store.AgentRef, thread string) error {
				for _, id := range ids {
					if err := appendRecoveryInput(w, ref, thread, id); err != nil {
						return err
					}
				}
				return nil
			})
			i, _ := acquireRecoveryFixtureLease(t, f, old)
			ctx := t.Context()
			strategy := string(RecoveryLoad)
			if mode == RecoveryBrief {
				strategy = string(mode)
			}
			journal := RecoveryJournal{Log: f.s.log}
			in, fresh, err := journal.BeginRecovery(ctx, store.ResumeIntent{AgentID: i.Ref.ID, RuntimeEpoch: i.Ref.RuntimeEpoch,
				SessionIncarnation: i.Ref.SessionIncarnation, InterruptionSeq: i.Seq, Strategy: strategy, IntentHash: "claimed-inputs", InputIDs: ids})
			if err != nil || !fresh {
				t.Fatalf("claim recovery: %+v fresh=%t err=%v", in, fresh, err)
			}
			opened := i.Ref
			if mode == RecoveryBrief {
				opened.ACPSessionID, opened.State = "replacement-acp", "ready"
				opened.SessionIncarnation++
				f.write(func(w *store.Writer) error { return w.PutAgent(opened, opened.Version) })
			}
			p := RecoveryPrompt{Key: recoveryPromptKey(i.Ref.ID, i.Seq), Mode: mode, Text: "resume fixture", Inputs: ids}
			seal := func(ref store.AgentRef, claim store.ResumeIntent, prompt RecoveryPrompt) (store.PromptIntent, bool, []event.Event, error) {
				var turn store.PromptIntent
				var fresh bool
				evs, err := f.s.log.Write(ctx, func(w *store.Writer) error {
					var err error
					turn, fresh, err = SealRecoveryPrompt(w, ref, claim, prompt)
					return err
				})
				return turn, fresh, evs, err
			}
			reject := func(name string, ref store.AgentRef, claim store.ResumeIntent, prompt RecoveryPrompt) {
				t.Helper()
				turn, fresh, evs, err := seal(ref, claim, prompt)
				if !errors.Is(err, store.ErrBotConflict) || fresh || len(evs) != 0 {
					t.Fatalf("%s: turn=%+v fresh=%t events=%d err=%v", name, turn, fresh, len(evs), err)
				}
			}
			wrong := opened
			wrong.RuntimeEpoch--
			reject("stale owner", wrong, in, p)
			wrong = opened
			wrong.SessionIncarnation++
			reject("wrong incarnation (+2 for brief)", wrong, in, p)
			if mode == RecoveryBrief {
				reject("brief did not replace original binding", i.Ref, in, p)
			}
			claim, prompt := in, p
			claim.IntentHash = "wrong-resume-hash"
			reject("wrong durable resume hash", opened, claim, p)
			claim = in
			claim.Version--
			reject("wrong durable resume version", opened, claim, p)
			claim.InputIDs = []string{ids[1], ids[0]}
			claim.Version, prompt.Inputs = in.Version, claim.InputIDs
			reject("different durable input order", opened, claim, prompt)

			turn, fresh, evs, err := seal(opened, in, p)
			if err != nil || !fresh || len(evs) != 1 || evs[0].Type != event.BotAgentPromptBegun || turn.TurnNo != 2 ||
				turn.Kind != "recovery" || turn.Key != p.Key || turn.InterruptionSeq != i.Seq || turn.RuntimeEpoch != opened.RuntimeEpoch ||
				turn.SessionIncarnation != opened.SessionIncarnation || !slices.Equal(turn.InputIDs, ids) || turn.IntentHash == in.IntentHash {
				t.Fatalf("seal: turn=%+v fresh=%t events=%d err=%v", turn, fresh, len(evs), err)
			}
			repeat := func() {
				t.Helper()
				again, fresh, evs, err := seal(opened, in, p)
				if err != nil || fresh || len(evs) != 0 || !reflect.DeepEqual(again, turn) {
					t.Fatalf("replay: turn=%+v fresh=%t events=%d err=%v", again, fresh, len(evs), err)
				}
			}
			repeat()
			prompt = p
			prompt.Text += " changed"
			reject("same key with different text", opened, in, prompt)
			if err := journal.RecordRecovery(ctx, i, in, RecoveryAccepted); err != nil {
				t.Fatal(err)
			}
			repeat()
		})
	}
}

func TestReadRecoveryInboxSQLite(t *testing.T) {
	f := newBotWorkFixture(t)
	const read, replied, delivered, report = "old-read", "old-replied", "old-delivered", "child-report"
	pending := []string{"waiting-z", "waiting-a", "waiting-m"}
	var deliveredAt, readAt, repliedAt int64
	old := interruptedAgentWithInbox(t, f, func(w *store.Writer, ref store.AgentRef, thread string) error {
		ids := []string{read, replied, delivered}
		for _, id := range append(slices.Clone(ids), pending...) {
			if err := appendRecoveryInput(w, ref, thread, id); err != nil {
				return err
			}
		}
		turn, err := w.BeginAgentPrompt(store.PromptIntent{AgentID: ref.ID, RuntimeEpoch: ref.RuntimeEpoch,
			SessionIncarnation: ref.SessionIncarnation, Key: "old-inputs", Kind: "messages", IntentHash: "old-inputs-proof", InputIDs: ids})
		if err != nil {
			return err
		}
		deliveredAt = time.Now().UnixMilli()
		evidence := store.DeliveryEvidence{AgentID: ref.ID, TurnNo: turn.TurnNo, RuntimeEpoch: ref.RuntimeEpoch,
			SessionIncarnation: ref.SessionIncarnation, Kind: "prompt_accepted", EvidenceID: "accepted", ObservedAt: deliveredAt}
		for _, id := range ids {
			evidence.MessageID = id
			if err := w.RecordAgentDelivery(evidence); err != nil {
				return err
			}
		}
		base := event.New(event.MessageAssistant, event.ActorSystem, thread, event.MessagePayload{MessageID: report, Content: recoveryFixtureBody})
		if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{ConversationID: ref.ConversationID, MessageID: report,
			From: "agent:" + ref.ID, Origin: "agent", Kind: "report", ReplyToID: replied,
			Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}},
		}); err != nil {
			return err
		}
		repliedAt = base.TS + 1
		if err := w.RecordAgentReplyReference(store.AgentReplyReference{AgentID: ref.ID, RuntimeEpoch: ref.RuntimeEpoch,
			SessionIncarnation: ref.SessionIncarnation, MessageID: replied, ReplyID: report, ObservedAt: repliedAt}); err != nil {
			return err
		}
		if err := w.SetAgentPromptState(ref.ID, turn.TurnNo, turn.RuntimeEpoch, turn.Version, "done"); err != nil {
			return err
		}
		readAt = repliedAt + 1
		evidence.MessageID, evidence.Kind, evidence.EvidenceID, evidence.ObservedAt = read, "turn_processed", "processed", readAt
		return w.RecordAgentDelivery(evidence)
	})
	i, _ := acquireRecoveryFixtureLease(t, f, old)
	ctx := t.Context()
	in, fresh, err := (RecoveryJournal{Log: f.s.log}).BeginRecovery(ctx, store.ResumeIntent{AgentID: i.Ref.ID, RuntimeEpoch: i.Ref.RuntimeEpoch,
		SessionIncarnation: i.Ref.SessionIncarnation, InterruptionSeq: i.Seq, Strategy: "brief", IntentHash: "inbox-claim"})
	if err != nil || !fresh {
		t.Fatalf("claim recovery: %+v fresh=%t err=%v", in, fresh, err)
	}
	f.write(func(w *store.Writer) error {
		return w.MarkRecoverySessionLost(i.Ref, i.Ref.RuntimeEpoch, i.Ref.SessionIncarnation, in)
	})
	want := []RecoveryReadReceipt{
		{MessageID: read, State: "read", DeliveredAt: deliveredAt, ReadAt: readAt, SessionLost: true},
		{MessageID: replied, State: "replied", DeliveredAt: deliveredAt, ReadAt: repliedAt, RepliedAt: repliedAt, ReplyMessageID: report, SessionLost: true},
	}
	for n := range want {
		routes, err := f.st.BotMessageRoutes(ctx, want[n].MessageID)
		if err != nil || len(routes) != 1 {
			t.Fatalf("read original route: %+v %v", routes, err)
		}
		want[n].MessageSeq = routes[0].MessageSeq
	}
	readPage := func(i AgentInterruption, limit int) (RecoveryInbox, error) {
		var got RecoveryInbox
		evs, err := f.s.log.Write(ctx, func(w *store.Writer) error {
			var err error
			got, err = ReadRecoveryInbox(ctx, w, i, limit)
			return err
		})
		if len(evs) != 0 {
			t.Fatalf("reading inbox appended %d events", len(evs))
		}
		return got, err
	}
	for _, limit := range []int{1, 2, 3, 64} {
		got, err := readPage(i, limit)
		if err != nil || got.MorePending != (limit < len(pending)) || got.MoreRead != (limit < len(want)) ||
			!slices.Equal(got.PreviouslyRead, want[:min(limit, len(want))]) || len(got.Pending) != min(limit, len(pending)) {
			t.Fatalf("limit %d: inbox=%+v receipt fixtures=%+v err=%v", limit, got, want, err)
		}
		for n, d := range got.Pending {
			if d != (store.AgentDelivery{MessageID: pending[n], Mode: store.DeliveryQueue, ClaimState: "pending"}) {
				t.Fatalf("limit %d candidate %d: %+v", limit, n, d)
			}
		}
		raw, err := json.Marshal(got)
		if err != nil || strings.Contains(string(raw), recoveryFixtureBody) {
			t.Fatalf("limit %d leaked message body or failed to encode: %s %v", limit, raw, err)
		}
	}
	for _, limit := range []int{0, 65} {
		if _, err := readPage(i, limit); !errors.Is(err, store.ErrBotConflict) {
			t.Fatalf("limit %d: %v", limit, err)
		}
	}
	if _, err := readPage(old, 2); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("stale owner read inbox: %v", err)
	}
}
