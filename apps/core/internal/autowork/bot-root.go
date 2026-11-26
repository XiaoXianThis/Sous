package autowork

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

// ResolveUserDelegate derives the minimal D2 authorization for a direct or
// handed-off user instruction. Turn.Roots should use the actual local inbox
// message ID as the grant ID, including for handoffs. Neither message prose
// nor a requested operation can grant auto-merge. An assembly with an explicit
// structured root or a supervisor delegation can supply a different resolver.
func ResolveUserDelegate(ctx context.Context, w *store.Writer, bt tool.BotTurn, args *botchat.DelegateArgs) (botchat.Authorization, error) {
	var a botchat.Authorization
	if args == nil || bt.Policy.ProjectID == "" || !slices.Contains(bt.Policy.InstructionIDs, args.AuthorizationID) {
		return a, botchat.RefuseTool(botchat.RefusalInvalidAuthorization, botchat.ErrDenied)
	}
	var seq int64
	var root, alias, kind string
	err := w.Tx().QueryRowContext(ctx, `SELECT b.message_seq,COALESCE(m.original_message_id,m.id),COALESCE(b.handoff_by,''),b.kind
	 FROM bot_messages b JOIN messages m ON m.id=b.id JOIN bot_inbox i ON i.message_id=b.id
	 WHERE b.id=? AND b.conversation_id=? AND b.origin='user' AND b.sender='user' AND i.recipient=? AND i.copy=0 AND i.authority='instruction'`,
		args.AuthorizationID, bt.ConversationID, "bot:"+bt.Policy.BotID).Scan(&seq, &root, &alias, &kind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return a, err
	}
	if err != nil {
		return a, botchat.RefuseTool(botchat.RefusalInvalidAuthorization, botchat.ErrDenied)
	}
	c, err := w.Conversation(bt.ConversationID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return a, err
	}
	if err != nil || c.BotID != bt.Policy.BotID || c.ArchivedAt != 0 {
		return a, botchat.RefuseTool(botchat.RefusalInvalidAuthorization, botchat.ErrDenied)
	}
	project := bt.Policy.ProjectID
	projectRef := botchat.ObjectRef{Type: botchat.ObjectProject, ID: project}
	objects := []botchat.ObjectRef{projectRef}
	targets := []botchat.ObjectRef{projectRef}
	if c.Kind == "topic" && c.SubjectID != "" {
		objects = append(objects, botchat.ObjectRef{Type: botchat.ObjectTopic, ID: c.SubjectID})
	}
	user := botchat.Actor{Kind: botchat.ActorUser, ID: "user"}
	delivery := botchat.Delivery{Actor: user, Recipient: botchat.Actor{Kind: botchat.ActorBot, ID: bt.Policy.BotID}, Route: botchat.RouteDirect, Kind: botchat.MessageKind(kind)}
	if alias != "" {
		if alias != botchat.SupervisorID || root == args.AuthorizationID {
			return a, botchat.RefuseTool(botchat.RefusalInvalidAuthorization, botchat.ErrDenied)
		}
		delivery.Actor = botchat.Actor{Kind: botchat.ActorBot, ID: alias}
		delivery.Route = botchat.RouteHandoff
		delivery.Handoff = &botchat.Handoff{RootMessageID: root, RootActor: user, RootRecipient: delivery.Actor}
	}
	g, err := directoryGrant(ctx, w, project)
	if err != nil {
		return a, directoryGrantRefusal(err)
	}
	scope := botchat.ProjectScope{ProjectID: project, Scope: botchat.Scope{Objects: objects, Operations: []botchat.Operation{botchat.OpDelegate, botchat.OpExecute}}}
	return botchat.Authorization{ProjectID: project, Targets: targets,
		Directory: botchat.DirectoryGrant{Active: true, Epoch: BotDirectoryEpoch(g.Epoch), Scope: scope},
		Grant: botchat.Grant{ID: args.AuthorizationID, BotID: bt.Policy.BotID, SourceSeq: seq, Kind: botchat.GrantUserMessage, Scope: scope, ExpiresAt: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC),
			User: &botchat.UserMessageGrant{RootID: root, DeliveryID: args.AuthorizationID, Delivery: delivery}}}, nil
}
