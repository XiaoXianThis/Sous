//go:build sous_bot_live_test

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// QualifyCodexRateLimit runs one turn on an isolated ledger. The caller gives
// only the Guest a shorter lifetime; the Hub is live to settle its failure.
func QualifyCodexRateLimit(ctx context.Context, log *eventlog.Log, role botchat.Role, guest botdriver.Guest, p provider.Provider) error {
	f, err := seedCodexQualification(ctx, log, role)
	if err != nil {
		return err
	}
	const model = "offline-rate-limit"
	s := f.supervisor(p, model, qualificationCodex{guest, func() bool { return true }})
	s.ctx = ctx
	if ran, _, err := s.nextBotTurn(ctx, f.botID); !ran || err != nil || ctx.Err() != nil {
		return fmt.Errorf("Hub did not settle the expired Guest: ran=%t (%v)", ran, err)
	}
	st := log.Store
	turn, err := st.LatestBotTurn(ctx, f.botID)
	if err != nil || turn.Reason != "model_failed" {
		return fmt.Errorf("unexpected terminal outcome: %s (%v)", turn.Reason, err)
	}
	failure, err := st.BotModelFailure(ctx, f.convID, f.messageID)
	if err != nil || failure == nil || failure.TurnNo != turn.TurnNo || failure.HTTPStatus != http.StatusTooManyRequests ||
		failure.Cause != provider.CauseRateLimited || failure.RetryAttempt != 0 || failure.RetryExhausted {
		return fmt.Errorf("original rate-limit receipt missing or reported as exhausted: %+v (%v)", failure, err)
	}
	var steps int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM bot_turn_steps WHERE tool='@model' AND bot_turn_steps.conversation_id=? AND turn_no=?`, f.convID, turn.TurnNo).Scan(&steps); err != nil || steps != 1 {
		return fmt.Errorf("expected one reservation on the original turn: %d (%v)", steps, err)
	}
	events, err := st.AuditEventsSince(ctx, 0, 1000)
	if err != nil {
		return err
	}
	usage, schedules := 0, 0
	for _, ev := range events {
		switch ev.Type {
		case event.UsageRecorded:
			usage++
			var u event.UsagePayload
			if ev.Decode(&u) != nil || u.BotID != f.botID || u.ConversationID != f.convID || u.TurnNo != turn.TurnNo || u.Role != string(role) || u.RequestNo != 1 || u.Provider != p.Name() || u.Model != model {
				return errors.New("unexpected attribution on the failed model attempt")
			}
		case event.BotTurnModelRetry:
			schedules++
			var r event.BotTurnModelRetryPayload
			if ev.Decode(&r) != nil || r.BotID != f.botID || r.ConversationID != f.convID || r.TurnNo != turn.TurnNo || r.Attempt != 1 || r.AfterRequest != 1 || r.HTTPStatus != 429 || r.Cause != provider.CauseRateLimited || r.At-ev.TS < (9*time.Minute).Milliseconds() {
				return errors.New("the retained retry schedule did not honor the long Retry-After")
			}
		}
	}
	if usage != 1 || schedules != 1 {
		return fmt.Errorf("expected one usage event and one unspent retry schedule, got %d/%d", usage, schedules)
	}
	routes, err := st.BotMessageRoutes(ctx, f.messageID)
	if err != nil || len(routes) != 1 || routes[0].ProcessedAt != 0 {
		return fmt.Errorf("rate-limited input was processed or lost: %v", err)
	}
	return nil
}
