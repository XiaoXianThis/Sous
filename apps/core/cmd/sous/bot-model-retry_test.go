package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/attach"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestDesktopBotModelRetryRetainsOriginalInput(t *testing.T) {
	t.Run("project lead", func(t *testing.T) { testDesktopBotModelRetry(t, false) })
	t.Run("supervisor", func(t *testing.T) { testDesktopBotModelRetry(t, true) })
}

func TestDesktopBotToolArgumentFailureRetry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		otherTool string
	}{
		{name: "pre-effect refusals only"},
		{name: "after committed tool", otherTool: "current_time"},
		{name: "unrecognized refusal", otherTool: "not_a_tool"},
		{name: "model-supplied metering name", otherTool: "@model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rounds atomic.Int32
			const body = "delegate the implementation"
			const args = `{"query":"private-query-marker","limit":1.0}`
			f := newBotE2EHub(t, deepScript(func(_ context.Context, r provider.Request) (provider.Response, error) {
				if r.System == "Connection check." {
					return deepText("OK")
				}
				round := rounds.Add(1)
				if round > 3 {
					if got, _, _ := deepInput(r); got != body {
						t.Error("retry did not use the original input")
					}
					return deepText("answer after explicit retry")
				}
				if round > 1 && !strings.Contains(r.Messages[len(r.Messages)-1].Parts[0].ToolResult.Content, "invalid_arguments at /limit: Use a whole JSON integer") {
					t.Error("model did not receive safe integer correction")
				}
				parts := []provider.Part{{ToolCall: &provider.ToolCall{ID: fmt.Sprint(round), Name: "thread_search", Args: []byte(args)}}}
				if round == 1 && tc.otherTool != "" {
					parts = append(parts, provider.Part{ToolCall: &provider.ToolCall{ID: "other", Name: tc.otherTool, Args: []byte(`{}`)}})
				}
				return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: parts}}, nil
			}), nil, nil)
			messages := "/api/v1/conversations/" + f.lead.ID + "/messages"
			var posted botchat.PostedMessage
			f.call("POST", messages, fmt.Sprintf(`{"client_message_id":"argument-retry","body":%q}`, body), http.StatusAccepted, &posted)
			var failure *store.BotModelFailure
			deepWait(t, "argument failure", func() bool {
				failure, _ = f.Store.BotModelFailure(f.ctx, f.lead.ID, posted.MessageID)
				return failure != nil
			})
			safe := tc.otherTool == ""
			if failure.TurnNo != 1 || failure.Reason != "tool_arguments" || failure.Retryable != safe || rounds.Load() != 3 {
				t.Fatalf("wrong failure or cutoff: %+v, rounds=%d", failure, rounds.Load())
			}
			step, err := f.Store.BotTurnStep(f.ctx, f.lead.ID, 1, 0)
			if err != nil || step.State != "rejected" || step.EffectRef != "" || !strings.Contains(step.Result, `"source":"bot_parser"`) ||
				!strings.Contains(step.Result, `"pointer":"/limit"`) || strings.Contains(step.Result, "private-query-marker") {
				t.Fatalf("wrong durable parser refusal: %+v (%v)", step, err)
			}
			var page struct {
				Messages []struct {
					ID      string                 `json:"id"`
					Failure *store.BotModelFailure `json:"model_failure"`
				} `json:"messages"`
			}
			f.call("GET", messages, "", http.StatusOK, &page)
			if len(page.Messages) != 1 || page.Messages[0].ID != posted.MessageID || page.Messages[0].Failure == nil ||
				page.Messages[0].Failure.Reason != "tool_arguments" || page.Messages[0].Failure.Retryable != safe {
				t.Fatalf("failure not projected on original message: %+v", page.Messages)
			}
			retry := messages + "/" + posted.MessageID + "/retry"
			if !safe {
				f.call("POST", retry, `{"turn_no":1}`, http.StatusConflict, nil)
				return
			}
			f.call("POST", retry, `{"turn_no":2}`, http.StatusNotFound, nil)
			f.call("POST", retry, `{"turn_no":1}`, http.StatusAccepted, nil)
			f.call("POST", retry, `{"turn_no":1}`, http.StatusAccepted, nil)
			deepWait(t, "explicit retry reply", func() bool {
				routes, err := f.Store.BotMessageRoutes(f.ctx, posted.MessageID)
				return err == nil && len(routes) == 1 && routes[0].Receipt.State == "replied"
			})
			if rounds.Load() != 4 {
				t.Fatalf("unexpected duplicate retry: %d rounds", rounds.Load())
			}
		})
	}
}

func testDesktopBotModelRetry(t *testing.T, supervisor bool) {
	t.Helper()
	const body, attachmentText = "answer this request", "original attachment contents"
	var calls atomic.Int32
	requests := make(chan provider.Request, 3)
	f := newBotE2EHub(t, deepScript(func(_ context.Context, r provider.Request) (provider.Response, error) {
		if r.System == "Connection check." {
			return deepText("OK")
		}
		n := calls.Add(1)
		if n == 1 || n == 5 || n == 9 {
			requests <- r
		}
		if n <= 8 {
			return provider.Response{}, &provider.APIError{Status: 502, RetryAfter: "0", Body: "private provider diagnostic"}
		}
		return deepText("answer on explicit retry")
	}), nil, nil)
	if supervisor {
		c, err := f.Store.BotMainConversation(f.ctx, event.BotSupervisorID)
		if err != nil {
			t.Fatal(err)
		}
		f.lead = c
	}
	file, err := attach.Open(filepath.Join(f.Cfg.DataDir, "attachments")).Save(strings.NewReader(attachmentText), "original.txt")
	if err != nil {
		t.Fatal(err)
	}
	messages := "/api/v1/conversations/" + f.lead.ID + "/messages"
	var posted botchat.PostedMessage
	f.call("POST", messages, fmt.Sprintf(`{"client_message_id":"model-retry","body":%q,"attachment_ids":[%q]}`, body, file.ID), http.StatusAccepted, &posted)
	deepReceive(t, requests, "original provider input")
	failureOf := func(turn int64) *store.BotModelFailure {
		t.Helper()
		var ret *store.BotModelFailure
		deepWait(t, "persisted failure metadata", func() bool {
			var err error
			ret, err = f.Store.BotModelFailure(f.ctx, f.lead.ID, posted.MessageID)
			return err == nil && ret != nil && ret.TurnNo == turn && ret.RetryExhausted
		})
		return ret
	}
	if !failureOf(1).Retryable {
		t.Fatal("original model failure unexpectedly blocked retry")
	}
	var page struct {
		Messages []struct {
			ID           string                 `json:"id"`
			ModelFailure *store.BotModelFailure `json:"model_failure"`
			Receipts     []struct {
				State string `json:"state"`
			} `json:"receipts"`
		} `json:"messages"`
	}
	f.call("GET", messages, "", http.StatusOK, &page)
	if len(page.Messages) != 1 || page.Messages[0].ID != posted.MessageID || page.Messages[0].ModelFailure == nil ||
		!page.Messages[0].ModelFailure.Retryable || len(page.Messages[0].Receipts) != 1 || page.Messages[0].Receipts[0].State != "delivered" {
		t.Fatalf("failure was not exposed on the original unreplied message: %+v", page.Messages)
	}
	if got := page.Messages[0].ModelFailure; got.Cause != provider.CauseUpstream || got.HTTPStatus != 502 {
		t.Fatalf("failure cause not exposed: %+v", got)
	}
	var raw json.RawMessage
	f.call("GET", messages, "", http.StatusOK, &raw)
	if strings.Contains(string(raw), "private provider diagnostic") {
		t.Fatalf("message page leaked the provider body: %s", raw)
	}

	retry := messages + "/" + posted.MessageID + "/retry"
	unauthorized := httptest.NewRequest("POST", f.Cfg.PublicURL+retry, strings.NewReader(`{"turn_no":1}`))
	unauthorized.Header.Set("Origin", f.Cfg.PublicURL)
	unauthorized.RemoteAddr = "127.0.0.1:12345"
	res := httptest.NewRecorder()
	f.HTTP.ServeHTTP(res, unauthorized)
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated retry = %d, want 401", res.Code)
	}
	otherBot, err := f.Store.BotForProject(f.ctx, "project-two")
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.Store.BotMainConversation(f.ctx, otherBot.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.call("POST", strings.Replace(retry, f.lead.ID, other.ID, 1), `{"turn_no":1}`, http.StatusNotFound, nil)
	f.call("POST", retry, `{"turn_no":1,"body":"replace the original"}`, http.StatusBadRequest, nil)
	f.call("POST", retry, `{"turn_no":1}`, http.StatusAccepted, nil)
	f.call("POST", retry, `{"turn_no":1}`, http.StatusAccepted, nil)
	assertRetryRequest := func() {
		t.Helper()
		r := deepReceive(t, requests, "explicit retry provider input")
		gotBody, gotID, _ := deepInput(r)
		var full strings.Builder
		for _, m := range r.Messages {
			full.WriteString(m.PlainText())
		}
		if gotBody != body || gotID != posted.MessageID || !strings.Contains(full.String(), attachmentText) {
			t.Fatalf("retry did not preserve original body, ID and attachment: %q %q %s", gotBody, gotID, full.String())
		}
	}
	assertRetryRequest()
	failureOf(2)
	f.call("POST", retry, `{"turn_no":1}`, http.StatusAccepted, nil) // replay old action, not the latest failure
	f.call("POST", retry, `{"turn_no":2}`, http.StatusAccepted, nil)
	assertRetryRequest()
	deepWait(t, "original message completed after retry", func() bool {
		routes, err := f.Store.BotMessageRoutes(f.ctx, posted.MessageID)
		return err == nil && len(routes) == 1 && routes[0].Receipt.State == "replied" && routes[0].ProcessedAt > 0
	})
	var retryEvents, userMessages int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT
		(SELECT count(*) FROM events WHERE thread_id=(SELECT thread_id FROM conversations WHERE id=?) AND type='bot.turn.retry_requested'),
		(SELECT count(*) FROM bot_messages WHERE conversation_id=? AND origin='user')`, f.lead.ID, f.lead.ID).Scan(&retryEvents, &userMessages); err != nil ||
		retryEvents != 2 || userMessages != 1 || calls.Load() != 9 {
		t.Fatalf("retry replayed or posted duplicate inputs: events=%d messages=%d calls=%d (%v)", retryEvents, userMessages, calls.Load(), err)
	}
	if failure, err := f.Store.BotModelFailure(f.ctx, f.lead.ID, posted.MessageID); err != nil || failure != nil {
		t.Fatalf("success retained old failure: %+v (%v)", failure, err)
	}

	// Desktop login replaces the fixture's session, so check CSRF last.
	grant, err := f.Auth.DesktopGrant(true)
	if err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRequest("POST", f.Cfg.PublicURL+"/api/v1/auth/desktop", strings.NewReader(`{"grant":`+strconv.Quote(grant)+`}`))
	login.Header.Set("Origin", f.Cfg.PublicURL)
	login.RemoteAddr = "127.0.0.1:12345"
	login.Header.Set("Content-Type", "application/json")
	res = httptest.NewRecorder()
	f.HTTP.ServeHTTP(res, login)
	if res.Code != http.StatusOK {
		t.Fatalf("desktop login for CSRF test = %d", res.Code)
	}
	for _, cookie := range res.Result().Cookies() {
		unauthorized.AddCookie(cookie)
	}
	res = httptest.NewRecorder()
	f.HTTP.ServeHTTP(res, unauthorized)
	if res.Code != http.StatusForbidden {
		t.Fatalf("retry without CSRF = %d, want 403", res.Code)
	}
}
