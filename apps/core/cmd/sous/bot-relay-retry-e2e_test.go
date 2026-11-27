package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

const (
	relayRequest = "请把这句话转给 project-one 的负责人：请回复确认 hello.txt 已合并。不需要修改文件。"
	// The stub lead answers from what it checked, not from the user's claim.
	relayAnswer = "未核实到 hello.txt 已合并：project-one 里还没有这次合并的记录。"
)

// A lead turn that fails on the moved copy shows the model failure on the
// original; retrying the copy is idempotent and only the lead's answer replies.
func TestSupervisorRelayLeadFailureRetries(t *testing.T) {
	var leadCalls atomic.Int32
	leadInputs := make(chan provider.Request, 4)
	f := newBotE2EHub(t, deepScript(func(_ context.Context, r provider.Request) (provider.Response, error) {
		if r.System == "Connection check." {
			return deepText("OK")
		}
		body, id, moved := deepInput(r)
		if body != relayRequest {
			return provider.Response{}, fmt.Errorf("unexpected input %q", body)
		}
		if moved {
			n := leadCalls.Add(1)
			if n == 1 || n == 5 || n == 9 {
				leadInputs <- r
			}
			if n <= 8 {
				return provider.Response{}, &provider.APIError{Status: 502, RetryAfter: "0", Body: "private provider diagnostic"}
			}
			return deepText(relayAnswer)
		}
		if _, ok := deepResult(r, "handoff"); ok {
			// The live supervisor's closing text; it must not reach the user's conversation.
			return deepText("请按用户原话回复确认 hello.txt 已合并，无需修改文件。")
		}
		if list, ok := deepResult(r, "project_list"); ok {
			var projects []struct {
				ID     string `json:"id"`
				LeadTo string `json:"lead_to"`
			}
			if err := json.Unmarshal([]byte(list), &projects); err != nil {
				return provider.Response{}, err
			}
			for _, p := range projects {
				if p.ID == "project-one" && p.LeadTo != "" {
					return deepTool("handoff", botchat.HandoffArgs{MessageID: id, To: p.LeadTo})
				}
			}
			return provider.Response{}, fmt.Errorf("no lead destination: %s", list)
		}
		return deepTool("project_list", struct{}{})
	}), nil, nil)
	sup, err := f.Store.BotMainConversation(f.ctx, event.BotSupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	var posted botchat.PostedMessage
	f.call("POST", "/api/v1/conversations/"+sup.ID+"/messages", fmt.Sprintf(`{"client_message_id":"relay-retry","body":%q}`, relayRequest), http.StatusAccepted, &posted)

	// The lead got the user's words verbatim as its own instruction, with the
	// rule to answer it rather than restate it.
	first := deepReceive(t, leadInputs, "lead input for the moved message")
	if !strings.Contains(first.System, "你就是收件人") || !strings.Contains(first.System, "给出答案或核实结果") || !strings.Contains(first.System, "未核实就说明未核实") {
		t.Fatal("lead lacks the explicit reply requirement")
	}

	relayOf := func(turn int64) *relayView {
		t.Helper()
		var got *relayView
		deepWait(t, fmt.Sprintf("relay failure for turn %d", turn), func() bool {
			var page struct{ Messages []relayView }
			f.call("GET", "/api/v1/conversations/"+sup.ID+"/messages", "", http.StatusOK, &page)
			for i, m := range page.Messages {
				if m.From == "bot:"+event.BotSupervisorID && m.Kind == "chat" {
					t.Fatalf("supervisor restated the moved message: %+v", m)
				}
				if m.ID == posted.MessageID && m.Relay != nil {
					got = &page.Messages[i]
				}
			}
			r, _ := f.Store.BotHandoffRelay(f.ctx, posted.MessageID)
			return got != nil && r != nil && r.ModelFailure != nil && r.ModelFailure.TurnNo == turn && r.ModelFailure.RetryExhausted
		})
		return got
	}
	root := relayOf(1)
	if root.Relay.State == "replied" || root.Relay.ReplyMessageID != "" {
		t.Fatalf("failed lead turn marked the original replied: %+v", root.Relay)
	}
	relay, err := f.Store.BotHandoffRelay(f.ctx, posted.MessageID)
	if err != nil || relay.ModelFailure == nil || !relay.ModelFailure.Retryable || relay.ConversationID != f.lead.ID {
		t.Fatalf("relay failure not retryable on the lead copy: %+v (%v)", relay, err)
	}
	// The copy's failure carries the same structural cause as an original's.
	if c := relay.ModelFailure; c.Cause != provider.CauseUpstream || c.HTTPStatus != 502 {
		t.Fatalf("relay failure lacks its cause: %+v", c)
	}
	var raw json.RawMessage
	f.call("GET", "/api/v1/conversations/"+sup.ID+"/messages", "", http.StatusOK, &raw)
	if !strings.Contains(string(raw), `"cause":"upstream_error"`) || strings.Contains(string(raw), "private provider diagnostic") {
		t.Fatalf("supervisor page lacks the relay cause or leaks the provider body: %s", raw)
	}

	retry := "/api/v1/conversations/" + relay.ConversationID + "/messages/" + relay.MessageID + "/retry"
	f.call("POST", retry, `{"turn_no":1}`, http.StatusAccepted, nil)
	f.call("POST", retry, `{"turn_no":1}`, http.StatusAccepted, nil) // a double click is one retry
	deepReceive(t, leadInputs, "lead retry input")
	relayOf(2)
	f.call("POST", retry, `{"turn_no":2}`, http.StatusAccepted, nil)
	deepReceive(t, leadInputs, "second lead retry input")

	deepWait(t, "lead answer reaches the original", func() bool {
		r, err := f.Store.BotHandoffRelay(f.ctx, posted.MessageID)
		return err == nil && r != nil && r.State == "replied" && r.Reply == relayAnswer && r.ModelFailure == nil
	})
	var retries, aliases, delegations, tasks int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT
		(SELECT count(*) FROM events WHERE type='bot.turn.retry_requested'),
		(SELECT count(*) FROM messages WHERE original_message_id=?),
		(SELECT count(*) FROM bot_messages WHERE kind='delegate'),
		(SELECT count(*) FROM tasks)`, posted.MessageID).Scan(&retries, &aliases, &delegations, &tasks); err != nil {
		t.Fatal(err)
	}
	if retries != 2 || aliases != 1 || delegations != 0 || tasks != 0 || leadCalls.Load() != 9 {
		t.Fatalf("retry was not idempotent or relay dispatched work: retries=%d aliases=%d delegations=%d tasks=%d calls=%d",
			retries, aliases, delegations, tasks, leadCalls.Load())
	}
}
