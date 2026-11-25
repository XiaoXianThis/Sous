package hub

import (
	"context"
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

func applyDesktopBotMergePermission(row store.Bot, perms *botchat.BotPerms) {
	if perms.Active && row.Kind == string(botchat.RoleLead) && row.ProjectID != "" &&
		slices.Contains(perms.Operations, botchat.OpExecute) && botchat.RequestedAutoMerge(row) {
		perms.AutoMerge = true
		perms.Operations = append(perms.Operations, botchat.OpAutoMerge)
	}
}

func (q *agentLaunchQueue) resolveDesktopBotDelegate(ctx context.Context, w *store.Writer, bt tool.BotTurn, args *botchat.DelegateArgs) (botchat.Authorization, error) {
	a, err := autowork.ResolveUserDelegate(ctx, w, bt, args)
	if err != nil || !q.log.Store.BotAgentsEnabled() || !slices.Contains(args.Scope.Operations, botchat.OpExecute) {
		return a, err
	}
	row, err := w.Bot(bt.Policy.BotID)
	if err != nil {
		return a, err
	}
	if row.Kind != string(botchat.RoleLead) || row.ArchivedAt != 0 || row.ProjectID != a.ProjectID ||
		row.PermVersion != bt.Policy.PermVersion || !botchat.RequestedAutoMerge(row) {
		return a, nil
	}
	helper, ok := guestwork.AgentByID(args.Helper)
	if !ok {
		return a, nil
	}
	if _, ok := qualifiedAgentProfile(q.authority.profile, helper.ID, helper.Version); !ok {
		return a, nil
	}
	source, err := q.service.AgentHelperSource(ctx, w, helper.ID)
	if err != nil || source != guestwork.SourceSous {
		return a, err
	}

	// Only the persisted owner opt-in can extend these ceilings. The work
	// remains confined to the original instruction, directory and requested
	// paths. The final merge gate still rechecks live authority and review.
	a.Grant.Scope.Operations = append(slices.Clone(a.Grant.Scope.Operations), botchat.OpAutoMerge)
	a.Directory.Scope.Operations = append(slices.Clone(a.Directory.Scope.Operations), botchat.OpAutoMerge)
	if !slices.Contains(args.Scope.Operations, botchat.OpAutoMerge) {
		args.Scope.Operations = append(slices.Clone(args.Scope.Operations), botchat.OpAutoMerge)
	}
	return a, nil
}
