package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestBotModelRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"429", &provider.APIError{Status: 429}, true},
		{"502", &provider.APIError{Status: 502}, true},
		{"deterministic schema error wrapped in 502", &provider.APIError{Status: 502, Body: `{"error":{"type":"invalid_request_error"}}`}, false},
		{"504", &provider.APIError{Status: 504}, true},
		{"network", &net.OpError{Op: "dial", Err: io.EOF}, true},
		{"before headers", context.DeadlineExceeded, true},
		{"interrupted stream", io.ErrUnexpectedEOF, true},
		{"401", &provider.APIError{Status: 401}, false},
		{"403", &provider.APIError{Status: 403}, false},
		{"quota", &provider.APIError{Status: 429, Body: `{"error":{"code":"insufficient_quota"}}`}, false},
		{"invalid request", &provider.APIError{Status: 400}, false},
		{"explicit http timeout", &provider.APIError{Status: 408}, false},
		{"cancelled", context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := recoverableBotModelError(tc.err); got != tc.want {
				t.Fatalf("retry = %v, want %v", got, tc.want)
			}
		})
	}
	for i, base := range [...]time.Duration{2 * time.Second, 8 * time.Second, 30 * time.Second} {
		if got := jitterBotRetry(botRetryDelays[i], 0); got != base*8/10 {
			t.Errorf("retry %d lower bound = %v", i+1, got)
		}
		if d := jitterBotRetry(botRetryDelays[i], 1) - base*12/10; d < 0 || d > time.Nanosecond*8 {
			t.Errorf("retry %d upper bound differs by %v", i+1, d)
		}
	}
	now := time.Unix(3600, 0).UTC()
	for _, tc := range []struct {
		name     string
		err      *provider.APIError
		want     time.Duration
		cooldown bool
	}{
		{"relative", &provider.APIError{Status: 502, RetryAfter: "13", ReceivedAt: now.Add(-time.Second)}, 12 * time.Second, false},
		{"date", &provider.APIError{Status: 502, RetryAfter: now.Add(3 * time.Second).Format(http.TimeFormat)}, 3 * time.Second, false},
		{"date passed", &provider.APIError{Status: 502, RetryAfter: now.Add(-time.Second).Format(http.TimeFormat)}, -time.Second, false},
		{"zero", &provider.APIError{Status: 429, RetryAfter: "0"}, 0, true},
		{"invalid", &provider.APIError{Status: 429, RetryAfter: "invalid"}, 2 * time.Second, true},
		{"cooldown extends header", &provider.APIError{Status: 429, RetryAfter: "13", ResetAt: now.Add(time.Minute)}, time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			due, cooldown := botRetryDeadline(now, tc.err, 2*time.Second)
			if due.Sub(now) != tc.want || tc.cooldown && !cooldown.Equal(due) || !tc.cooldown && !cooldown.IsZero() {
				t.Fatalf("retry due %v, cooldown %v", due.Sub(now), cooldown)
			}
		})
	}
}

func TestBotModelRetrySameTurnRepliesOnce(t *testing.T) {
	f := newBotFixture(t)
	const id = "same-turn"
	f.msg(f.pm, id, "answer exactly once", "chat", "user", false, true, false)
	var calls int
	var first provider.Request
	var times []time.Time
	opt := f.options(scriptedBot(func(ctx context.Context, req provider.Request, emit func(provider.Delta)) (provider.Response, error) {
		calls++
		times = append(times, f.now())
		if calls == 1 {
			first = req
			return provider.Response{}, &provider.APIError{Status: 429, RetryAfter: "12", ResetAt: f.now().Add(14 * time.Second)}
		}
		if failure, err := f.st.BotModelFailure(ctx, f.pm.ID, id); err != nil || failure != nil {
			t.Fatalf("waiting receipt remained during provider attempt %d: %+v (%v)", calls, failure, err)
		}
		if !reflect.DeepEqual(first, req) {
			t.Fatal("automatic retry changed the exact provider request")
		}
		if calls == 2 {
			emit(provider.Delta{Text: "discard this partial stream"})
			return provider.Response{}, io.ErrUnexpectedEOF
		}
		return botText("one reply"), nil
	}), nil)
	opt.Bot.RetryDelay = 0
	var waits int
	opt.Bot.retryWait = func(ctx context.Context, due time.Time) error {
		waits++
		failure, err := f.st.BotModelFailure(ctx, f.pm.ID, id)
		if err != nil || failure == nil || failure.RetryAttempt != waits || failure.TurnNo != 1 || failure.Retryable {
			t.Fatalf("retry receipt during wait %d: %+v (%v)", waits, failure, err)
		}
		_, err = f.log.Write(ctx, func(w *store.Writer) error { return w.RequestBotModelRetry(f.pm.ID, id, 1) })
		if !errors.Is(err, store.ErrBotConflict) {
			t.Fatalf("manual click during automatic retry: %v", err)
		}
		f.clock.Store(due.Add(time.Millisecond).UnixMilli())
		return nil
	}
	if !f.next(opt, f.p.ID) || f.next(opt, f.p.ID) || calls != 3 || waits != 2 {
		t.Fatalf("provider calls = %d, scheduled waits = %d", calls, waits)
	}
	if first, second := times[1].Sub(times[0]), times[2].Sub(times[1]); first < 14*time.Second || first > 14*time.Second+time.Millisecond || second < 6400*time.Millisecond || second > 9601*time.Millisecond {
		t.Fatalf("retry delays = %v, %v", first, second)
	}
	if got := f.latest(f.p.ID); got.TurnNo != 1 || got.State != "done" {
		t.Fatalf("retry used a different turn: %+v", got)
	}
	if got := f.receipt(id); got.Receipt.State != "replied" || got.ProcessedAt == 0 {
		t.Fatalf("original receipt not completed: %+v", got)
	}
	msgs, err := f.st.ConversationMessagesAfter(f.ctx, f.pm.ID, 0, 0)
	if err != nil || len(msgs) != 2 || msgs[1].Content != "one reply" {
		t.Fatalf("expected only the original message and the successful reply: %+v (%v)", msgs, err)
	}
	for n := range calls {
		step, err := f.st.BotTurnStep(f.ctx, f.pm.ID, 1, store.BotModelOrdinal+n)
		if err != nil || step.State != "committed" || step.Tool != "@model" {
			t.Errorf("attempt %d has no ledger admission: %+v (%v)", n+1, step, err)
		}
	}
	evs, err := f.st.AuditEventsSince(f.ctx, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var transitions []string
	for _, ev := range evs {
		var state event.BotTurnStatePayload
		if ev.Type == event.BotTurnState && ev.Decode(&state) == nil && state.ConversationID == f.pm.ID && state.TurnNo == 1 {
			transitions = append(transitions, state.State)
		}
	}
	if want := []string{"started", "retrying", "resumed", "retrying", "resumed", "done"}; !reflect.DeepEqual(transitions, want) {
		t.Fatalf("public turn transitions = %v, want %v", transitions, want)
	}
	var usage int
	if err := f.st.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM events WHERE type='usage.recorded' AND json_extract(payload,'$.conversation_id')=? AND json_extract(payload,'$.turn_no')=1`, f.pm.ID).Scan(&usage); err != nil || usage != 3 {
		t.Fatalf("usage rows = %d (%v)", usage, err)
	}
}

func TestBotModelRetryWaitSurvivesWorkerRestart(t *testing.T) {
	f := newBotFixture(t)
	const id = "resume-wait"
	f.msg(f.pm, id, "answer after restart", "chat", "user", false, true, false)
	start := f.now()
	var calls int
	opt := f.options(scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
		calls++
		if calls == 1 {
			return provider.Response{}, &provider.APIError{Status: 429, RetryAfter: "15"}
		}
		if f.now().Before(start.Add(15 * time.Second)) {
			t.Fatalf("provider called at %v before cooldown elapsed", f.now())
		}
		return botText("one reply"), nil
	}), nil)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	opt.Bot.retryWait = func(context.Context, time.Time) error { cancel(); return ctx.Err() }
	s := New(opt)
	if _, _, err := s.nextBotTurn(ctx, f.p.ID); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("shutdown during wait: calls=%d, error=%v", calls, err)
	}
	failure, err := f.st.BotModelFailure(f.ctx, f.pm.ID, id)
	if err != nil || failure == nil || failure.RetryAttempt != 1 {
		t.Fatalf("retry schedule after shutdown: %+v (%v)", failure, err)
	}
	if _, err := f.st.BotTurnStep(f.ctx, f.pm.ID, 1, store.BotModelOrdinal+1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("parked retry already spent its second admission: %v", err)
	}
	opt.Bot.retryWait = func(ctx context.Context, due time.Time) error {
		if _, err := f.st.BotTurnStep(ctx, f.pm.ID, 1, store.BotModelOrdinal+1); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("restarted worker admitted the retry before waiting: %v", err)
		}
		f.clock.Store(due.UnixMilli())
		return nil
	}
	if !f.next(opt, f.p.ID) || calls != 2 || f.receipt(id).Receipt.State != "replied" || f.latest(f.p.ID).TurnNo != 1 {
		t.Fatalf("did not continue the original turn after waiting: calls=%d", calls)
	}
}

func TestBotModelRetryRecoveryDoesNotReplayUnconfirmedFirstAdmission(t *testing.T) {
	for _, driver := range []string{"builtin", "guest"} {
		t.Run(driver, func(t *testing.T) {
			f := &botFixture{t: t, ctx: context.Background()}
			f.clock.Store(time.Now().UnixMilli())
			path := filepath.Join(t.TempDir(), "workspace.db")
			f.open(path)
			f.seed()
			const id = "unconfirmed"
			f.msg(f.pm, id, "do not repeat", "chat", "user", false, true, false)
			var calls, driverRuns int
			p := scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
				calls++
				return provider.Response{}, context.Canceled
			})
			opt := f.options(p, nil)
			if driver == "guest" {
				useTestDriver(t, f, &opt, func(ctx context.Context, _ TurnInput, _ ToolCatalog, tools ToolExecutor) TurnResult {
					driverRuns++
					tools.ProxyModel(ctx, "/v1/responses", []byte(`{"input":"do not repeat"}`))
					return TurnResult{}
				})
			}
			s := New(opt)
			bot, err := f.st.Bot(f.ctx, f.p.ID)
			if err != nil {
				t.Fatal(err)
			}
			b, _, err := s.claimBotWork(f.ctx, bot, store.BotTurn{})
			if err != nil || b.turn.TurnNo != 1 {
				t.Fatalf("claim: %+v (%v)", b.turn, err)
			}
			if n, err := s.reserveProxyModelCall(f.ctx, b); err != nil || n != 0 {
				t.Fatalf("first admission = %d (%v)", n, err)
			}
			// Simulate disappearance after a send but before the accounting write.
			_, _ = p.Stream(f.ctx, b.req, nil)
			if err := f.st.Close(); err != nil {
				t.Fatal(err)
			}
			f.open(path)
			if err := f.log.EnableBotChat(f.ctx); err != nil {
				t.Fatal(err)
			}
			opt.Log = f.log
			if !f.next(opt, f.p.ID) || f.next(opt, f.p.ID) || calls != 1 || driverRuns != 0 {
				t.Fatalf("restart replayed upstream or driver: calls=%d driver=%d", calls, driverRuns)
			}
			if got := f.latest(f.p.ID); got.State != "blocked" || got.Reason != "model_unconfirmed" || got.TurnNo != 1 {
				t.Fatalf("incorrect recovery outcome: %+v", got)
			}
			failure, err := f.st.BotModelFailure(f.ctx, f.pm.ID, id)
			if err != nil || failure == nil || failure.Reason != "model_unconfirmed" || failure.Retryable || failure.RetryExhausted {
				t.Fatalf("receipt = %+v (%v)", failure, err)
			}
			_, err = f.log.Write(f.ctx, func(w *store.Writer) error { return w.RequestBotModelRetry(f.pm.ID, id, 1) })
			if !errors.Is(err, store.ErrBotConflict) || f.next(opt, f.p.ID) {
				t.Fatalf("explicit replay escaped the fence: %v", err)
			}
			if _, err := f.st.BotTurnStep(f.ctx, f.pm.ID, 1, store.BotModelOrdinal+1); !errors.Is(err, store.ErrNotFound) || len(proxyUsage(t, f)) != 0 {
				t.Fatalf("recovery created another admission or fabricated usage: %v", err)
			}
		})
	}
}

func TestBotModelRetryGuestDeadlinePreservesObserved429(t *testing.T) {
	for _, boundary := range []string{"deadline", "user_stop", "authority_changed"} {
		t.Run(boundary, func(t *testing.T) {
			f := newBotFixture(t)
			const id = "guest-rate-limit"
			f.msg(f.pm, id, "go", "chat", "user", false, true, false)
			var calls int
			waiting := make(chan struct{})
			wire := make(chan provider.Served, 1)
			opt := f.options(scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
				calls++
				return provider.Response{}, &provider.APIError{Status: 429, RetryAfter: "600"}
			}), nil)
			opt.Bot.retryWait = func(ctx context.Context, due time.Time) error {
				if due.Sub(f.now()) != 10*time.Minute {
					t.Errorf("wrong cooldown: %v", due.Sub(f.now()))
				}
				close(waiting)
				<-ctx.Done()
				return ctx.Err()
			}
			var s *Supervisor
			useTestDriver(t, f, &opt, func(ctx context.Context, in TurnInput, _ ToolCatalog, tools ToolExecutor) TurnResult {
				var guest context.Context
				var expire context.CancelFunc
				guest, expire = context.WithCancel(ctx)
				defer expire()
				go func() { wire <- tools.ProxyModel(guest, "/v1/responses", []byte(`{"input":"go"}`)) }()
				<-waiting
				// Start the short fake-Guest lifetime only after reaching wait, so
				// fixture setup time cannot race the first scripted request.
				timeout, stop := context.WithTimeout(ctx, 5*time.Millisecond)
				defer stop()
				switch boundary {
				case "user_stop":
					f.append(event.BotTurnFinished, event.ActorUser, f.pm.ThreadID, event.BotTurnStatePayload{
						BotID: f.p.ID, ConversationID: f.pm.ID, TurnNo: in.Checkpoint.TurnNo, State: "stopped", ReasonCode: "stopped",
					})
					s.cancelBotTurn(f.p.ID, f.pm.ID, in.Checkpoint.TurnNo)
				case "authority_changed":
					f.append(event.BotPut, event.ActorUser, "", event.BotPutPayload{BotID: f.p.ID,
						ExpectedPermVersion: &f.p.PermVersion, Perms: json.RawMessage(`{"tools":[]}`)})
				}
				<-timeout.Done()
				expire()
				// The driver unwinds before its request handler returns.
				return TurnResult{Err: timeout.Err()}
			})
			s = New(opt)
			more, _, err := s.nextBotTurn(f.ctx, f.p.ID)
			if err != nil || !more || calls != 1 || len(proxyUsage(t, f)) != 1 {
				t.Fatalf("expected one metered call: again=%v calls=%d error=%v", more, calls, err)
			}
			if out := recvBot(t, wire); out.Status != http.StatusConflict {
				t.Fatalf("expired guest received a provider result: %+v", out)
			}
			turn := f.latest(f.p.ID)
			failure, err := f.st.BotModelFailure(f.ctx, f.pm.ID, id)
			if err != nil {
				t.Fatal(err)
			}
			switch boundary {
			case "deadline":
				if turn.Reason != "model_failed" || failure == nil || failure.HTTPStatus != 429 || failure.Cause != provider.CauseRateLimited || failure.RetryExhausted || failure.RetryAttempt != 0 {
					t.Fatalf("lost rate-limit cause or claimed exhaustion: %s %+v", turn.Reason, failure)
				}
			case "user_stop":
				if turn.State != "stopped" || failure != nil {
					t.Fatalf("model failure overwrote user stop: %+v %+v", turn, failure)
				}
			case "authority_changed":
				if turn.Reason != "authority_changed" || failure != nil {
					t.Fatalf("model failure overrode stale fence: %+v %+v", turn, failure)
				}
			}
			if _, err := f.st.BotTurnStep(f.ctx, f.pm.ID, 1, store.BotModelOrdinal+1); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("Guest acquired a retry admission beyond its lifetime: %v", err)
			}
		})
	}
}
