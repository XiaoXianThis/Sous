package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// The scripted provider stands in for the upstream; nothing leaves the process.
func TestBotModelFailureRecordsCause(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		cause  string
		status int
	}{
		{"bad gateway", &provider.APIError{Status: 502, Body: "<html>upstream https://api.example/v1 sk-secret</html>"}, provider.CauseUpstream, 502},
		{"invalid request in gateway error", &provider.APIError{Status: 502, Body: `{"error":{"code":"invalid_request","message":"private provider diagnostic"}}`}, provider.CauseBadRequest, 502},
		{"gateway timeout", &provider.APIError{Status: 504}, provider.CauseTimeout, 504},
		{"rate limited", &provider.APIError{Status: 429}, provider.CauseRateLimited, 429},
		{"quota", &provider.APIError{Status: 429, Body: `{"error":{"code":"insufficient_quota","message":"key sk-secret"}}`}, provider.CauseQuota, 429},
		{"auth", &provider.APIError{Status: 401, Body: `{"error":{"message":"bad key sk-secret"}}`}, provider.CauseAuth, 401},
		{"model unavailable", &provider.APIError{Status: 404, Body: `{"error":{"code":"model_not_found"}}`}, provider.CauseModelUnavailable, 404},
		{"bad request", &provider.APIError{Status: 400, Body: "private provider diagnostic"}, provider.CauseBadRequest, 400},
		{"deadline", fmt.Errorf("call: %w", context.DeadlineExceeded), provider.CauseTimeout, 0},
		{"net timeout", &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}, provider.CauseTimeout, 0},
		{"connection refused", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, provider.CauseNetwork, 0},
		{"cut stream", fmt.Errorf("sse: %w", io.ErrUnexpectedEOF), provider.CauseNetwork, 0},
		{"stream event", errors.New("overloaded"), provider.CauseStream, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBotFixture(t)
			f.msg(f.pm, "cause", "answer this", "chat", "user", false, true, false)
			var calls int
			opt := f.options(scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
				calls++
				return provider.Response{}, tc.err
			}), scriptedBotTools{})
			if !f.next(opt, f.p.ID) {
				t.Fatal("failed turn did not run")
			}
			if got := f.latest(f.p.ID); got.State != "blocked" || got.Reason != "model_failed" {
				t.Fatalf("turn = %+v", got)
			}
			failure, err := f.st.BotModelFailure(f.ctx, f.pm.ID, "cause")
			if err != nil || failure == nil || failure.Retryable != recoverableBotModelError(tc.err) || failure.Reason != "" ||
				failure.Cause != tc.cause || failure.HTTPStatus != tc.status {
				t.Fatalf("failure = %+v (%v), want cause %q status %d", failure, err, tc.cause, tc.status)
			}
			// Only the closed code and the status are persisted, never the body.
			var payload string
			if err := f.st.DB().QueryRowContext(f.ctx, `SELECT payload FROM events WHERE type='bot.turn.finished' ORDER BY seq DESC LIMIT 1`).Scan(&payload); err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"sk-secret", "api.example", "private provider diagnostic", "overloaded"} {
				if strings.Contains(payload, secret) {
					t.Fatalf("finished event leaked %q: %s", secret, payload)
				}
			}
			if transient := recoverableBotModelError(tc.err); transient && calls != 4 || !transient && calls != 1 {
				t.Fatalf("automatic retry policy changed: %d calls (transient=%v)", calls, transient)
			}
		})
	}
}

func TestBotModelRetryIdempotence(t *testing.T) {
	const id = "retry"
	setup := func(t *testing.T, path string) (*botFixture, *int, Options, func(error)) {
		f := &botFixture{t: t, ctx: context.Background()}
		f.clock.Store(time.Now().UnixMilli())
		f.open(path)
		f.seed()
		f.msg(f.pm, id, "answer this", "chat", "user", false, true, false)
		calls := new(int)
		var fail []error
		opt := f.options(scriptedBot(func(_ context.Context, r provider.Request, _ func(provider.Delta)) (provider.Response, error) {
			*calls++
			if !strings.Contains(requestText(r), "answer this") {
				t.Error("retry lost the original input")
			}
			if len(fail) > 0 {
				err := fail[0]
				fail = fail[1:]
				return provider.Response{}, err
			}
			return provider.Response{Message: provider.Text(provider.RoleAssistant, "answered")}, nil
		}), scriptedBotTools{})
		return f, calls, opt, func(err error) { fail = append(fail, err) }
	}
	request := func(f *botFixture, turn int64) error {
		_, err := f.log.Write(f.ctx, func(w *store.Writer) error { return w.RequestBotModelRetry(f.pm.ID, id, turn) })
		return err
	}
	count := func(f *botFixture, query string) (n int) {
		if err := f.st.DB().QueryRowContext(f.ctx, query).Scan(&n); err != nil {
			f.t.Fatal(err)
		}
		return n
	}
	retryEvents := func(f *botFixture) int {
		return count(f, `SELECT count(*) FROM events WHERE type='bot.turn.retry_requested'`)
	}
	userMessages := func(f *botFixture) int { return count(f, `SELECT count(*) FROM bot_messages WHERE origin='user'`) }

	t.Run("rapid repeated clicks start one successor", func(t *testing.T) {
		f, calls, opt, fail := setup(t, ":memory:")
		for range 4 {
			fail(&provider.APIError{Status: 502})
		}
		if !f.next(opt, f.p.ID) || *calls != 4 {
			t.Fatal("first turn did not exhaust three retries")
		}
		failed := f.latest(f.p.ID)
		for range 5 {
			if err := request(f, failed.TurnNo); err != nil {
				t.Fatal(err)
			}
		}
		if n := retryEvents(f); n != 1 {
			t.Fatalf("repeated clicks recorded %d retry requests", n)
		}
		// Accepted but not yet started: the message is no longer shown as failed.
		if failure, err := f.st.BotModelFailure(f.ctx, f.pm.ID, id); err != nil || failure != nil {
			t.Fatalf("queued retry still shows the failure: %+v (%v)", failure, err)
		}
		if !f.next(opt, f.p.ID) || f.next(opt, f.p.ID) || *calls != 5 {
			t.Fatalf("retry ran %d model calls, want 5", *calls)
		}
		if r := f.receipt(id); r.Receipt.State != "replied" || r.ProcessedAt == 0 || userMessages(f) != 1 {
			t.Fatalf("retry did not answer the same message once: %+v, %d user messages", r, userMessages(f))
		}
	})

	t.Run("click while the successor is running", func(t *testing.T) {
		f, _, opt, fail := setup(t, ":memory:")
		for range 4 {
			fail(&provider.APIError{Status: 502})
		}
		f.next(opt, f.p.ID)
		failed := f.latest(f.p.ID)
		if err := request(f, failed.TurnNo); err != nil {
			t.Fatal(err)
		}
		inner := opt.Provider
		var during error
		var saw bool
		opt.Provider = scriptedBot(func(ctx context.Context, r provider.Request, d func(provider.Delta)) (provider.Response, error) {
			if running := f.latest(f.p.ID); running.State == "started" && running.TurnNo > failed.TurnNo {
				saw = true
				during = request(f, failed.TurnNo) // the same stale click
				if err := request(f, running.TurnNo); !errors.Is(err, store.ErrBotConflict) {
					t.Errorf("retry of the running turn = %v, want conflict", err)
				}
			}
			return inner.Stream(ctx, r, d)
		})
		if !f.next(opt, f.p.ID) || !saw || during != nil || retryEvents(f) != 1 {
			t.Fatalf("click during the running retry: saw=%v %v, %d requests", saw, during, retryEvents(f))
		}
		if f.next(opt, f.p.ID) || f.receipt(id).Receipt.State != "replied" {
			t.Fatal("running retry was started twice or did not finish")
		}
	})

	t.Run("retry rejected by provider is not retried again", func(t *testing.T) {
		f, calls, opt, fail := setup(t, ":memory:")
		for range 4 {
			fail(&provider.APIError{Status: 502})
		}
		fail(&provider.APIError{Status: 401})
		f.next(opt, f.p.ID)
		first := f.latest(f.p.ID)
		if err := request(f, first.TurnNo); err != nil {
			t.Fatal(err)
		}
		f.next(opt, f.p.ID)
		second := f.latest(f.p.ID)
		failure, err := f.st.BotModelFailure(f.ctx, f.pm.ID, id)
		if err != nil || failure == nil || failure.TurnNo != second.TurnNo || failure.Cause != provider.CauseAuth || failure.Retryable {
			t.Fatalf("second failure = %+v (%v)", failure, err)
		}
		if err := request(f, first.TurnNo); err != nil { // replayed old click: accepted, no effect
			t.Fatal(err)
		}
		if f.next(opt, f.p.ID) || *calls != 5 {
			t.Fatal("a stale retry restarted the turn")
		}
		if err := request(f, second.TurnNo); !errors.Is(err, store.ErrBotConflict) {
			t.Fatalf("retry of auth failure: %v", err)
		}
	})

	t.Run("state survives a restart", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "workspace.db")
		f, calls, opt, fail := setup(t, path)
		for range 4 { // exhaust the automatic retries
			fail(&provider.APIError{Status: 502})
		}
		f.next(opt, f.p.ID)
		failed := f.latest(f.p.ID)
		reopen := func() {
			t.Helper()
			if err := f.st.Close(); err != nil {
				t.Fatal(err)
			}
			f.open(path)
			if err := f.log.EnableBotChat(f.ctx); err != nil {
				t.Fatal(err)
			}
			opt.Log = f.log
		}
		reopen()
		failure, err := f.st.BotModelFailure(f.ctx, f.pm.ID, id)
		if err != nil || failure == nil || failure.Cause != provider.CauseUpstream || failure.HTTPStatus != 502 || !failure.Retryable {
			t.Fatalf("failure after restart = %+v (%v)", failure, err)
		}
		if err := request(f, failed.TurnNo); err != nil {
			t.Fatal(err)
		}
		reopen()
		if failure, _ := f.st.BotModelFailure(f.ctx, f.pm.ID, id); failure != nil {
			t.Fatalf("accepted retry reappeared as failed after restart: %+v", failure)
		}
		if err := request(f, failed.TurnNo); err != nil || retryEvents(f) != 1 {
			t.Fatalf("click after restart: %v, %d requests", err, retryEvents(f))
		}
		if !f.next(opt, f.p.ID) || f.next(opt, f.p.ID) || *calls != 5 || f.receipt(id).Receipt.State != "replied" {
			t.Fatalf("retry after restart: %d calls", *calls)
		}
		reopen()
		if failure, _ := f.st.BotModelFailure(f.ctx, f.pm.ID, id); failure != nil || userMessages(f) != 1 {
			t.Fatalf("after restart: %+v, %d user messages", failure, userMessages(f))
		}
	})
}
