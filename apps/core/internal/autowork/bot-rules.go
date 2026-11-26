package autowork

import (
	"context"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// BotRuleRequest describes the actual AutoWork action being authorized. Verify
// is an optional command for the existing isolated runner, never a host tool.
type BotRuleRequest struct {
	ProjectID, HelperID, Verify string
	Stage                       botchat.Stage
}

type BotRules func(context.Context, *store.Writer, BotRuleRequest) (botchat.ExecutionRules, error)

// f566f22: apps/core/internal/leadagent/tools.go:327-379 and apps/core/internal/autowork/work.go:243-339, 479-525, 705-713 show task_execute/AutoWork do not read permission_mode; ACP approval is apps/core/cmd/sous-execution-agent/acp.go:211-220,265.
// NewWorkstationRules matches the f566f22 desktop task_execute path. Node
// permission modes and the Node approver do not apply to 0037 AutoWork: it
// runs on the isolated project copy and the Guest ACP client answers its own
// permission requests. In particular, do not apply Node's command policy to
// an optional Guest verification command. Host delivery still uses the
// separate 0037 artifact, hard-rule and independent review checks.
func NewWorkstationRules() BotRules {
	return func(ctx context.Context, w *store.Writer, in BotRuleRequest) (botchat.ExecutionRules, error) {
		var rules botchat.ExecutionRules
		verify := strings.TrimSpace(in.Verify)
		switch {
		case !guestwork.Helper(in.HelperID):
			return rules, botchat.RefuseTool(botchat.RefusalUnknownHelper, botchat.ErrDenied)
		case verify != "" && !guestwork.Command(verify):
			return rules, botchat.RefuseTool(botchat.RefusalInvalidVerification, botchat.ErrDenied)
		case verify == "" && in.HelperID == guestwork.HelperLite:
			return rules, botchat.RefuseTool(botchat.RefusalVerificationRequired, botchat.ErrDenied)
		}
		if _, err := directoryGrant(ctx, w, in.ProjectID); err != nil {
			return rules, directoryGrantRefusal(err)
		}
		switch in.Stage {
		case botchat.StageTool, botchat.StageApproval:
			rules.Allowed = []botchat.Operation{botchat.OpDelegate, botchat.OpExecute}
		case botchat.StageStart:
			rules.Allowed = []botchat.Operation{botchat.OpExecute}
		case botchat.StageDelivery:
			rules.Allowed = []botchat.Operation{botchat.OpExecute, botchat.OpAutoMerge}
			rules.MergeGateOK = true
		case botchat.StageMerge:
			rules.Allowed = []botchat.Operation{botchat.OpAutoMerge}
			// Eligible for review, not a passing review. The actual merge still
			// requires the global switch, bot/root permission and the verdict.
			rules.MergeGateOK = true
		default:
			return rules, botchat.ErrDenied
		}
		// The bridge checks the turn, ownership, scope, queue and slots;
		// the shared AutoWork runtime enforces budgets and isolated execution.
		rules.BudgetOK, rules.StateOK, rules.ScopeOK = true, true, true
		return rules, nil
	}
}
