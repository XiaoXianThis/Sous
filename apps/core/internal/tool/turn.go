package tool

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// Turn describes the supervisor turn a tool runs in.
type Turn struct {
	ThreadID     string
	MainThreadID string
	// ProjectID is set in a project chat: the turn may only touch this project.
	ProjectID string
	// ReplyTo is the seq of the user message the turn answers: messages a
	// tool adds to the conversation (a consultant's answer) belong to it.
	ReplyTo int64
	// FirstSeq is the first unanswered message, stable across interrupted turns.
	FirstSeq int64
	// TopicID is the topic the turn answers (chat-topics): tasks it creates
	// and messages tools add belong to it.
	TopicID string
	Bot     *BotTurn // nil only for the legacy registry
}

// BotTurn attaches the persisted claim and the effective policy from the bot
// scheduler. Neither tool JSON nor message text may supply these facts.
type BotTurn struct {
	Policy         botchat.Turn
	Perms          botchat.BotPerms
	ConversationID string
	TurnNo         int64
	SignalIDs      []string
}

// WithBotTurn keeps the existing thread/topic metadata when adding a bot claim.
func WithBotTurn(ctx context.Context, b BotTurn) context.Context {
	t := TurnFrom(ctx)
	t.Bot = &b
	t.ProjectID = b.Policy.ProjectID
	return WithTurn(ctx, t)
}

// BotTool checks the real active turn and bot again at invocation. With a
// writer, the checks and subsequent scoped writes share one transaction.
func BotTool(ctx context.Context, st *store.Store, w *store.Writer, name string) (BotTurn, error) {
	t := TurnFrom(ctx)
	if t.Bot == nil || st == nil || !st.BotChatEnabled() {
		return BotTurn{}, botchat.ErrDenied
	}
	b := *t.Bot
	p := b.Policy
	if b.TurnNo <= 0 || p.Generation <= 0 || p.BotID != b.Perms.BotID || p.ProjectID != b.Perms.ProjectID ||
		p.ProjectID != t.ProjectID || p.PermVersion != b.Perms.Version || !b.Perms.AllowsTool(p.Mode, name) {
		return BotTurn{}, botchat.ErrDenied
	}
	getBot, getTurn := func(id string) (store.Bot, error) { return st.Bot(ctx, id) },
		func(id string) (store.BotTurn, error) { return st.ActiveBotTurn(ctx, id) }
	if w != nil {
		getBot, getTurn = w.Bot, w.ActiveBotTurn
	}
	live, err := getBot(p.BotID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return BotTurn{}, err
	}
	if err != nil || live.ArchivedAt != 0 || live.ProjectID != p.ProjectID ||
		(live.ID == botchat.SupervisorID && live.Kind != string(botchat.RoleSupervisor)) ||
		(live.ID != botchat.SupervisorID && live.Kind != string(botchat.RoleLead)) {
		return BotTurn{}, botchat.ErrDenied
	}
	active, err := getTurn(p.BotID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return BotTurn{}, err
	}
	if err != nil || live.PermVersion != p.PermVersion || active.BotID != p.BotID || active.PermVersion != p.PermVersion ||
		active.TurnNo != b.TurnNo || active.ConversationID != b.ConversationID || active.Mode != string(p.Mode) || active.InputSeq != p.Generation {
		return BotTurn{}, botchat.ErrStaleVersion
	}
	if len(p.GrantIDs) != 0 || len(p.ApprovalSeqs) != 0 || p.DirectoryEpoch != 0 {
		var snapshot struct {
			Roots struct {
				GrantIDs       []string `json:"grant_ids"`
				ApprovalSeqs   []int64  `json:"approval_seqs"`
				DirectoryEpoch int64    `json:"directory_epoch"`
			} `json:"roots"`
		}
		if json.Unmarshal(active.Snapshot, &snapshot) != nil || !slices.Equal(snapshot.Roots.GrantIDs, p.GrantIDs) ||
			!slices.Equal(snapshot.Roots.ApprovalSeqs, p.ApprovalSeqs) || snapshot.Roots.DirectoryEpoch != p.DirectoryEpoch {
			return BotTurn{}, botchat.ErrStaleVersion
		}
	}
	if len(p.InstructionIDs) != 0 || len(b.SignalIDs) != 0 {
		type input struct {
			ID        string
			Seq       int64
			Signal    bool
			Authority botchat.Authority
			Copy      bool
		}
		var inputs []input
		if err := json.Unmarshal(active.Inputs, &inputs); err != nil {
			return BotTurn{}, botchat.ErrStaleVersion
		}
		for _, id := range p.InstructionIDs {
			if !slices.ContainsFunc(inputs, func(i input) bool {
				return i.ID == id && i.Seq > 0 && i.Seq <= p.Generation && !i.Signal && !i.Copy && i.Authority == botchat.Instruction
			}) {
				return BotTurn{}, botchat.ErrDenied
			}
		}
		for _, id := range b.SignalIDs {
			if !slices.ContainsFunc(inputs, func(i input) bool {
				return i.ID == id && i.Seq > 0 && i.Seq <= p.Generation && i.Signal
			}) {
				return BotTurn{}, botchat.ErrDenied
			}
		}
	}
	return b, nil
}

// HasBotInstruction verifies an actual claimed, non-copy instruction at
// the writer; a historic or newly arrived ID cannot bless a current turn.
func HasBotInstruction(ctx context.Context, w *store.Writer, b BotTurn) bool {
	ok, _ := CheckBotInstruction(ctx, w, b)
	return ok
}

// CheckBotInstruction distinguishes missing instructions from storage failures.
func CheckBotInstruction(ctx context.Context, w *store.Writer, b BotTurn) (bool, error) {
	for _, id := range b.Policy.InstructionIDs {
		m, err := w.ResolveMessage(b.ConversationID, id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return false, err
		}
		if err != nil || m.Legacy || strings.TrimSpace(m.Content) == "" || m.BotKind == string(botchat.KindSteer) || m.BotKind == string(botchat.KindStop) {
			continue
		}
		ok, err := readBotInstruction(ctx, w, b, id)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

func botInstruction(ctx context.Context, w *store.Writer, b BotTurn, id string) bool {
	ok, _ := readBotInstruction(ctx, w, b, id)
	return ok
}

func readBotInstruction(ctx context.Context, w *store.Writer, b BotTurn, id string) (bool, error) {
	var ok bool
	err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_inbox i JOIN bot_messages m ON m.id=i.message_id
	 WHERE m.id=? AND m.conversation_id=? AND i.recipient=? AND i.copy=0 AND i.authority='instruction'
	 AND i.message_seq<=? AND i.processed_at IS NULL)`, id, b.ConversationID, "bot:"+b.Policy.BotID, b.Policy.Generation).Scan(&ok)
	return ok, err
}

// RenderBotResult changes only the result content. Its provider role, call ID
// and error bit stay out of band, including for unregistered tool calls.
func RenderBotResult(name string, result provider.ToolResult) provider.ToolResult {
	if !botchat.ToolAllowed(botchat.RoleSupervisor, botchat.ModeChat, name) &&
		!botchat.ToolAllowed(botchat.RoleLead, botchat.ModeChat, name) && !botchat.ToolAllowed(botchat.RoleLead, botchat.ModeTriage, name) {
		name = "unknown"
	}
	result.Content = botchat.RenderData("tool:"+name, result.Content)
	return result
}

type turnKey struct{}

// WithTurn attaches the turn to ctx for the tools it calls.
func WithTurn(ctx context.Context, t Turn) context.Context {
	return context.WithValue(ctx, turnKey{}, t)
}

// TurnFrom returns the turn attached to ctx, if any.
func TurnFrom(ctx context.Context) Turn {
	t, _ := ctx.Value(turnKey{}).(Turn)
	return t
}
