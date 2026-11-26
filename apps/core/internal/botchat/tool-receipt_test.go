package botchat

import (
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestSendToolReceiptUsesPersistedRoute(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	lead, sup := f.project("p", "App"), f.conv("")
	fromLead := Actor{Kind: ActorBot, ID: lead.BotID}
	fromSup := Actor{Kind: ActorBot, ID: sup.BotID}
	toSup := "bot:" + sup.BotID
	check := func(posted PostedMessage, want string) {
		t.Helper()
		f.write(func(w *store.Writer) error {
			got, err := f.SendReceipt(f.ctx, w, posted)
			if err != nil || got != want {
				t.Fatalf("send receipt = %q (%v), want %q", got, err, want)
			}
			return nil
		})
	}
	user := f.output(Output{Actor: fromLead, To: "user", ConversationID: lead.ID, Kind: KindChat, Body: "Hello"})
	check(user, "消息已写入老板的对话。")
	if state := f.receipts(user.MessageID)[0].State; state != "sending" {
		t.Fatalf("receipt accidentally advanced user delivery to %s", state)
	}

	info := f.output(Output{Actor: fromLead, To: toSup, ConversationID: sup.ID, Kind: KindInfo, Body: "For your information"})
	check(info, "消息已排队，正在合批收集普通通知。")
	f.output(Output{Actor: fromLead, To: toSup, ConversationID: sup.ID, Kind: KindInfo, Urgent: true, Body: "Urgent"})
	check(info, "消息已加入投递队列。")
	in := f.post(sup, UserMessage{Body: "Start a turn"})
	if err := f.DeliverInbox(f.ctx, toSup); err != nil {
		t.Fatal(err)
	}
	check(info, "消息已送达对方收件箱。")
	var turn event.BotTurnStartedPayload
	f.write(func(w *store.Writer) error {
		var err error
		turn, err = f.startTurn(w, sup, in.MessageID)
		return err
	})
	busy := f.output(Output{Actor: fromLead, To: toSup, ConversationID: sup.ID, Kind: KindChat, Body: "While busy"})
	check(busy, "消息已排队，对方当前回合结束后才可处理。")
	f.write(func(w *store.Writer) error {
		return appendAt(w, f.now(), event.BotTurnFinished, event.ActorSystem, sup.ThreadID, event.BotTurnStatePayload{
			BotID: sup.BotID, ConversationID: sup.ID, TurnNo: turn.TurnNo, State: "done",
		})
	})
	deadline := f.now().Add(time.Minute).UnixMilli()
	f.output(Output{Actor: fromSup, To: "user", ConversationID: sup.ID, Kind: KindAsk, Body: "Optional question?", Deadline: deadline, OnExpire: "remind_once"})
	check(busy, "消息已加入投递队列。")
	f.output(Output{Actor: fromSup, To: "user", ConversationID: sup.ID, Kind: KindAsk, Body: "Your decision?", Wait: true, Deadline: deadline, OnExpire: "remind_once"})
	check(busy, "消息已进入对方收件箱，对方还有问题在等老板回答，请提醒老板。")
	f.clock.Store(deadline)
	check(busy, "消息已加入投递队列。")
}

func TestHandoffToolReceiptUsesCurrentRouteOnDuplicate(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	sup, lead := f.conv(""), f.project("p", "App")
	root := f.post(sup, UserMessage{Body: "Hand this off"})
	actor := Actor{Kind: ActorBot, ID: sup.BotID}
	args := HandoffArgs{MessageID: root.MessageID, To: "bot:" + lead.BotID}
	handoff := func(want string) PostedMessage {
		t.Helper()
		var post PostedMessage
		f.write(func(w *store.Writer) error {
			var err error
			post, err = f.AppendHandoff(f.ctx, w, sup.ID, actor, args)
			if err != nil {
				return err
			}
			got, err := f.HandoffReceipt(f.ctx, w, post)
			if err != nil || got != want {
				t.Fatalf("handoff receipt = %q (%v), want %q", got, err, want)
			}
			return nil
		})
		return post
	}
	first := handoff("移交的消息已加入投递队列。")
	if err := f.DeliverInbox(f.ctx, args.To); err != nil {
		t.Fatal(err)
	}
	second := handoff("移交的消息已送达对方收件箱。")
	if !second.Replayed || second.MessageID != first.MessageID {
		t.Fatalf("handoff duplicate returned new effect: %+v -> %+v", first, second)
	}
}
