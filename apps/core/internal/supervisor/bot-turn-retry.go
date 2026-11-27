package supervisor

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/workquota"
)

var botRetryDelays = [...]time.Duration{2 * time.Second, 8 * time.Second, 30 * time.Second}

func recoverableBotModelError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	cause, status := provider.FailureCause(err)
	switch cause {
	case provider.CauseAuth, provider.CauseQuota, provider.CauseBadRequest,
		provider.CauseContextLength, provider.CauseModelUnavailable:
		return false
	}
	if status != 0 {
		return status == http.StatusTooManyRequests || status >= 500 && status <= 599
	}
	// Untyped errors at this boundary are provider stream failures, not tool,
	// admission, or usage-write failures (those never get a botModelError).
	return true
}

func botRetryDeadline(now time.Time, err error, delay time.Duration) (due, cooldown time.Time) {
	due = now.Add(delay)
	var api *provider.APIError
	if !errors.As(err, &api) {
		return due, time.Time{}
	}
	observed := api.ReceivedAt
	if observed.IsZero() || observed.After(now) {
		observed = now
	}
	if after := workquota.RetryAfterAt(observed, api.RetryAfter); !after.IsZero() {
		due = after
	} else if date, parseErr := http.ParseTime(api.RetryAfter); parseErr == nil {
		due = date // a past but valid HTTP date means no further wait
	}
	if api.Status == http.StatusTooManyRequests {
		if api.ResetAt.After(due) {
			due = api.ResetAt
		}
		cooldown = due
	}
	return due, cooldown
}

func jitterBotRetry(delay time.Duration, fraction float64) time.Duration {
	return time.Duration(float64(delay) * (0.8 + 0.4*fraction))
}

func (s *Supervisor) waitForBotModel(ctx context.Context, due time.Time) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		if s.modelCooldown.After(due) {
			due = s.modelCooldown
		}
		s.mu.Unlock()
		if wait := due.Sub(s.opt.Now()); wait > 0 {
			if s.opt.Bot.retryWait != nil {
				if err := s.opt.Bot.retryWait(ctx, due); err != nil {
					return err
				}
			} else {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
			continue // another bot may have observed a longer 429 cooldown
		}
		return nil
	}
}

// A parked claim resumes its remaining wait before the driver can consume the
// next admission. If a retry already spent its admission when the process
// stopped, its outcome is unknown: do not send that attempt again.
func (s *Supervisor) resumeBotModelRetry(ctx context.Context, b botWork) (bool, error) {
	var retry event.BotTurnModelRetryPayload
	var spent bool
	_, _, err := s.opt.Log.Store.Write(ctx, func(w *store.Writer) error {
		var err error
		spent, err = w.BotModelAdmissionUnconfirmed(b.conv.ID, b.turn.TurnNo)
		if err != nil || spent {
			return err
		}
		retry, err = w.LatestBotModelAutoRetry(b.conv.ID, b.turn.TurnNo)
		if err != nil || retry.Attempt == 0 {
			return err
		}
		safe, err := w.BotTurnModelOnly(b.conv.ID, b.turn.TurnNo)
		if err != nil || !safe {
			return err // a progressed turn uses normal tool-ledger recovery
		}
		_, err = w.BotTurnStep(b.conv.ID, b.turn.TurnNo, store.BotModelOrdinal+retry.AfterRequest)
		spent = err == nil
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	})
	if err == nil && !spent && retry.Attempt != 0 {
		err = s.waitForBotModel(ctx, time.UnixMilli(retry.At))
	}
	return spent, err
}

func (e *turnExecutor) streamWithModelRetry(ctx context.Context, n int, req provider.Request, emit func(provider.Delta)) (provider.Response, error) {
	s, b := e.s, e.work
	var retry event.BotTurnModelRetryPayload
	_, _, err := s.opt.Log.Store.Write(ctx, func(w *store.Writer) error {
		var err error
		retry, err = w.LatestBotModelAutoRetry(b.conv.ID, b.turn.TurnNo)
		return err
	})
	if err != nil {
		return provider.Response{}, err
	}
	var due time.Time
	if retry.Attempt != 0 {
		due = time.UnixMilli(retry.At) // also honored when recovering a claim after shutdown
	}
	defer func() {
		e.mu.Lock()
		e.retrying = false
		e.mu.Unlock()
	}()
	var lastFailure *botModelError
	for {
		if err := s.waitForBotModel(ctx, due); err != nil {
			if lastFailure != nil {
				return provider.Response{}, lastFailure // the Guest lost the wait, not the observed upstream response
			}
			return provider.Response{}, err
		}
		if retry.AfterRequest == n+1 {
			// This admission is also the public transition out of the wait.
			n, err = s.reserveProxyModelCall(ctx, b)
			if err != nil {
				if lastFailure != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
					return provider.Response{}, lastFailure
				}
				return provider.Response{}, err
			}
			s.mu.Lock()
			s.active[b.bot.ID].Step = n
			s.mu.Unlock()
		} else {
			// The initial or recovered request already has an admission.
			_, _, err := s.opt.Log.Store.Write(ctx, func(w *store.Writer) error { return s.liveBotTurn(ctx, w, b) })
			if err != nil {
				return provider.Response{}, err
			}
		}
		if err := ctx.Err(); err != nil {
			if lastFailure != nil {
				return provider.Response{}, lastFailure
			}
			return provider.Response{}, errBotModelUnconfirmed
		}
		// Never expose a discarded attempt to the driver. In particular a
		// partial stream cannot become a reply or a tool call.
		var deltas []provider.Delta
		resp, err := s.streamBotModel(ctx, b, n, s.opt.Provider, req.WithCompleteStream(), func(d provider.Delta) {
			if emit != nil {
				deltas = append(deltas, d)
			}
		})
		if err == nil {
			for _, d := range deltas {
				emit(d)
			}
			return resp, nil
		}
		var failed *botModelError
		if ctx.Err() != nil || !errors.As(err, &failed) || !recoverableBotModelError(failed.cause) {
			return resp, err
		}
		attempt := retry.Attempt + 1
		delay := jitterBotRetry(botRetryDelays[min(attempt, len(botRetryDelays))-1], rand.Float64())
		if s.opt.Bot.RetryDelay < 0 {
			delay = 0
		} else if s.opt.Bot.RetryDelay > 0 {
			delay = s.opt.Bot.RetryDelay
		}
		now := s.opt.Now()
		next, cooldown := botRetryDeadline(now, failed.cause, delay)
		s.mu.Lock()
		if cooldown.After(s.modelCooldown) {
			s.modelCooldown = cooldown
		}
		if s.modelCooldown.After(next) {
			next = s.modelCooldown
		}
		s.mu.Unlock()
		if attempt > len(botRetryDelays) {
			return resp, err
		}
		cause, status := provider.FailureCause(failed.cause)
		retry = event.BotTurnModelRetryPayload{BotID: b.bot.ID, ConversationID: b.conv.ID, TurnNo: b.turn.TurnNo,
			Attempt: attempt, AfterRequest: n + 1, At: next.UnixMilli(), Cause: cause, HTTPStatus: status}
		ok, scheduleErr := e.scheduleModelRetry(ctx, retry)
		if scheduleErr != nil {
			if errors.Is(scheduleErr, context.Canceled) || errors.Is(scheduleErr, context.DeadlineExceeded) {
				return resp, err
			}
			return provider.Response{}, scheduleErr
		}
		if !ok {
			return resp, err
		}
		due, lastFailure = next, failed
	}
}

func (e *turnExecutor) scheduleModelRetry(ctx context.Context, retry event.BotTurnModelRetryPayload) (bool, error) {
	// Check the ledger and close the tool/admission gate under the same
	// executor lock, so a concurrent guest tool cannot slip into the wait.
	e.mu.Lock()
	defer e.mu.Unlock()
	s, b := e.s, e.work
	var scheduled bool
	_, err := s.opt.Log.Write(ctx, func(w *store.Writer) error {
		if err := s.liveBotTurn(ctx, w, b); err != nil {
			return err
		}
		safe, err := w.BotTurnModelOnly(b.conv.ID, b.turn.TurnNo)
		if err != nil || !safe {
			return err
		}
		if _, err := w.BotTurnStep(b.conv.ID, b.turn.TurnNo, store.BotModelOrdinal+MaxSteps-1); !errors.Is(err, store.ErrNotFound) {
			if err != nil {
				return err
			}
			return errBotBudget
		}
		_, err = w.Append(botEvent(event.BotTurnModelRetry, b.conv.ThreadID, s.opt.Now().UnixMilli(), retry))
		scheduled = err == nil
		return err
	})
	if err == nil && scheduled {
		e.retrying = true
	}
	return scheduled, err
}
