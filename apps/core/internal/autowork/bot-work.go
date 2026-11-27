package autowork

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

// BotBridgeOptions are trusted, transaction-local policy resolvers. Missing
// Permissions or Rules deny work; neither may reenter Store or take Service.mu.
// ResolveDelegate defaults to ResolveUserDelegate and can also resolve trusted
// structured roots and ancestors. It must never promote model arguments into
// authority.
type BotBridgeOptions struct {
	Permissions     func(context.Context, store.Bot) (botchat.BotPerms, error)
	ResolveDelegate func(context.Context, *store.Writer, tool.BotTurn, *botchat.DelegateArgs) (botchat.Authorization, error)
	Rules           BotRules
	Router          *botchat.Router
	// MarkAgentWork runs for a new Delegate after assignment, in the caller's
	// writer. Report true only after marking the task; false leaves it on P2.
	// An error must abort the caller's transaction.
	MarkAgentWork func(w *store.Writer, taskID, helperID string) (bool, error)
	// ResolveAgentResult runs outside the writer. Return only the completed
	// host transfer for the exact stored candidate, not a worker-supplied path.
	ResolveAgentResult func(context.Context, DeliveryEntry) (guestwork.Result, error)
}

type BotBridge struct {
	s       *Service
	options BotBridgeOptions
}

// NewBotBridge installs the P2 adapters before recovery or scheduling starts.
func NewBotBridge(s *Service, options BotBridgeOptions) *BotBridge {
	if s == nil {
		return nil
	}
	if options.ResolveDelegate == nil {
		options.ResolveDelegate = ResolveUserDelegate
	}
	b := &BotBridge{s: s, options: options}
	s.bot = b
	return b
}

func (b *BotBridge) enabled() bool { return b != nil && b.s.log.Store.BotChatEnabled() }

// BotDirectoryEpoch converts the existing opaque grant generation to the
// positive token used by a bot turn. The full epoch is also checked on jobs.
func BotDirectoryEpoch(epoch string) int64 {
	if epoch == "" {
		return 0
	}
	h := sha256.Sum256([]byte(epoch))
	return int64(binary.BigEndian.Uint64(h[:])>>1) | 1
}

func (s *Service) BotDirectoryEpoch(ctx context.Context, projectID string) (int64, error) {
	g, err := s.grant(ctx, projectID)
	return BotDirectoryEpoch(g.Epoch), err
}

type botPolicy struct {
	Turn      botchat.Turn
	Root      botchat.Grant
	Targets   []botchat.ObjectRef
	Directory botchat.DirectoryGrant
	PlanTask  *botchat.PlanTask
	Scope     botchat.Scope
	AutoMerge bool
}

func (b *BotBridge) effective(ctx context.Context, w *store.Writer, id string) (botchat.BotPerms, error) {
	if !b.enabled() || b.options.Permissions == nil {
		return botchat.BotPerms{}, botchat.ErrDenied
	}
	row, err := w.Bot(id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return botchat.BotPerms{}, err
	}
	if err != nil || row.ArchivedAt != 0 || row.Kind != "lead" {
		return botchat.BotPerms{}, botchat.ErrDenied
	}
	p, err := b.options.Permissions(ctx, row)
	if err != nil {
		return botchat.BotPerms{}, err
	}
	if !p.Active || p.BotID != row.ID || p.ProjectID != row.ProjectID || p.Version != row.PermVersion {
		return botchat.BotPerms{}, botchat.ErrDenied
	}
	return p, nil
}

func (b *BotBridge) rules(ctx context.Context, w *store.Writer, a *botchat.Authorization, verify string) error {
	if b.options.Rules == nil {
		return botchat.ErrDenied
	}
	r, err := b.options.Rules(ctx, w, BotRuleRequest{ProjectID: a.ProjectID, HelperID: a.Assignee.HelperID, Verify: verify, Stage: a.Stage})
	if err != nil {
		return err
	}
	r.Generation = a.Turn.Generation
	r.Slots = b.s.Slots
	if r.Slots <= 0 {
		r.Slots = DefaultSlots()
	}
	a.Rules = r
	return nil
}

func directoryGrant(ctx context.Context, w *store.Writer, project string) (g grant, err error) {
	err = w.Tx().QueryRowContext(ctx, `SELECT g.directory,g.identity,g.model,g.epoch,g.since_seq FROM auto_work_grants g JOIN projects p ON p.id=g.project_id WHERE g.project_id=? AND p.archived_at=0`, project).Scan(&g.Directory, &g.Identity, &g.Model, &g.Epoch, &g.Since)
	return
}

func directoryGrantRefusal(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return botchat.RefuseTool(botchat.RefusalProjectNotBound, botchat.ErrDenied)
	}
	return err
}

func resolveObjects(ctx context.Context, w *store.Writer, a *botchat.Authorization) error {
	a.Objects = make(map[botchat.ObjectRef]string)
	refs := append(slices.Clone(a.Targets), a.Grant.Scope.Objects...)
	refs = append(refs, a.Directory.Scope.Objects...)
	if a.NewScope != nil {
		refs = append(refs, a.NewScope.Objects...)
	}
	for _, d := range a.Chain {
		refs = append(refs, d.Scope.Objects...)
	}
	for _, ref := range refs {
		if a.Objects[ref] != "" {
			continue
		}
		var q string
		switch ref.Type {
		case botchat.ObjectProject:
			q = `SELECT id FROM projects WHERE id=? AND archived_at=0`
		case botchat.ObjectTopic:
			q = `SELECT project_id FROM topics WHERE id=?`
		case botchat.ObjectPlan:
			q = `SELECT project_id FROM plans WHERE id=?`
		case botchat.ObjectTask:
			q = `SELECT project_id FROM tasks WHERE id=?`
		default:
			return botchat.ErrScopeConflict
		}
		var actual string
		if err := w.Tx().QueryRowContext(ctx, q, ref.ID).Scan(&actual); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if actual != a.ProjectID {
			return botchat.ErrScopeConflict
		}
		a.Objects[ref] = actual
	}
	return nil
}

// AuthorizeDelegate is the C hook for a lead -> helper tool call.
func (b *BotBridge) AuthorizeDelegate(ctx context.Context, w *store.Writer, bt tool.BotTurn, args *botchat.DelegateArgs) (botchat.Authorization, error) {
	var a botchat.Authorization
	if !b.enabled() || b.options.ResolveDelegate == nil {
		return a, botchat.ErrDenied
	}
	if args == nil || args.Helper == "" || args.To != "" {
		return a, botchat.ErrInvalid
	}
	if len(bt.Policy.ApprovalSeqs) == 0 {
		ok, err := tool.CheckBotInstruction(ctx, w, bt)
		if err != nil {
			return a, err
		}
		if !ok {
			return a, botchat.RefuseTool(botchat.RefusalInstructionRequired, botchat.ErrDenied)
		}
	}
	var err error
	a, err = b.options.ResolveDelegate(ctx, w, bt, args)
	if err != nil {
		return a, err
	}
	if a.Grant.ID != args.AuthorizationID || a.ProjectID != bt.Policy.ProjectID {
		return a, botchat.RefuseTool(botchat.RefusalInvalidAuthorization, botchat.ErrDenied)
	}
	a.Turn = bt.Policy
	a.Perms, err = b.effective(ctx, w, bt.Policy.BotID)
	if err != nil {
		return a, err
	}
	bt.Perms = a.Perms
	if _, err := tool.BotTool(tool.WithBotTurn(ctx, bt), b.s.log.Store, w, "delegate"); err != nil {
		return a, err
	}
	if a.Grant.Kind == botchat.GrantPlanApproved {
		// Approved tasks are bound to the immutable plan body and ordinal;
		// they are not arbitrary delegate arguments.
		return a, botchat.RefuseTool(botchat.RefusalPlanTaskRequired, botchat.ErrDenied)
	}
	a.Now, a.Stage, a.Operation = time.Now(), botchat.StageTool, botchat.OpDelegate
	a.Assignee = botchat.Assignee{HelperID: args.Helper}
	a.NewScope, a.Deadline, a.QuoteID = &args.Scope, time.UnixMilli(args.Deadline), args.QuoteID
	if !slices.Contains(args.Scope.Operations, botchat.OpExecute) {
		return a, botchat.RefuseTool(botchat.RefusalExecuteScopeRequired, botchat.ErrDenied)
	}
	if args.ReviewTaskID != "" && !botchat.CanRead(a.Perms, botchat.ReadTarget{Kind: botchat.ReadTask, ProjectID: a.ProjectID, Visible: true}) {
		return a, botchat.ErrDenied
	}
	for _, id := range args.DependsOn {
		a.Targets = append(a.Targets, botchat.ObjectRef{Type: botchat.ObjectTask, ID: id})
	}
	if args.TopicID != "" {
		a.Targets = append(a.Targets, botchat.ObjectRef{Type: botchat.ObjectTopic, ID: args.TopicID})
	}
	if args.PlanID != "" {
		a.Targets = append(a.Targets, botchat.ObjectRef{Type: botchat.ObjectPlan, ID: args.PlanID})
	}
	if err := b.checkAuthorization(ctx, w, &a, args.Verify); err != nil {
		return a, err
	}
	if !slices.Contains(a.Rules.Allowed, botchat.OpExecute) {
		return a, botchat.RefuseTool(botchat.RefusalExecuteNotAllowed, botchat.ErrDenied)
	}
	return a, nil
}

func (b *BotBridge) checkAuthorization(ctx context.Context, w *store.Writer, a *botchat.Authorization, verify string) error {
	if err := b.checkAuthorizationFacts(ctx, w, a, verify); err != nil {
		return err
	}
	return botchat.Authorize(*a)
}

func (b *BotBridge) checkAuthorizationFacts(ctx context.Context, w *store.Writer, a *botchat.Authorization, verify string) error {
	g, err := directoryGrant(ctx, w, a.ProjectID)
	if err != nil {
		return directoryGrantRefusal(err)
	}
	if a.Grant.SourceSeq <= g.Since {
		return botchat.RefuseTool(botchat.RefusalInstructionPredatesBinding, botchat.ErrDenied)
	}
	if a.Directory.Epoch != BotDirectoryEpoch(g.Epoch) {
		return botchat.RefuseTool(botchat.RefusalStaleAuthorization, botchat.ErrDenied)
	}
	if err := resolveObjects(ctx, w, a); err != nil {
		return err
	}
	if err := checkRoot(ctx, w, a.Grant, g.Since); err != nil {
		return err
	}
	for i := range a.Chain {
		if err := reloadDelegation(w, a.Grant, &a.Chain[i]); err != nil {
			return err
		}
	}
	return b.rules(ctx, w, a, verify)
}

func checkRoot(ctx context.Context, w *store.Writer, root botchat.Grant, since int64) error {
	var ok bool
	var err error
	switch root.Kind {
	case botchat.GrantUserMessage:
		if root.User == nil {
			return botchat.RefuseTool(botchat.RefusalInvalidAuthorization, botchat.ErrDenied)
		}
		err = w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages b JOIN messages m ON m.id=b.id
		 JOIN bot_inbox i ON i.message_id=b.id JOIN messages r ON r.id=COALESCE(m.original_message_id,m.id)
		 JOIN events e ON e.seq=r.event_seq WHERE b.message_seq=? AND b.id=? AND r.id=? AND b.origin='user'
		 AND b.sender='user' AND b.kind NOT IN ('steer','stop') AND LENGTH(TRIM(r.content))>0 AND i.recipient=? AND i.copy=0 AND i.authority='instruction' AND e.actor='user' AND e.type='message.user' AND e.seq>?)`,
			root.SourceSeq, root.User.DeliveryID, root.User.RootID, "bot:"+root.BotID, since).Scan(&ok)
	case botchat.GrantPlanApproved:
		if root.Plan == nil {
			return botchat.RefuseTool(botchat.RefusalInvalidAuthorization, botchat.ErrDenied)
		}
		p := root.Plan.Task
		err = w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plans p JOIN events e ON e.seq=p.approved_seq
		 WHERE p.id=? AND p.version=? AND p.project_id=? AND e.seq=? AND e.type='plan.approved' AND e.actor='user'
		 AND json_extract(e.payload,'$.plan_id')=p.id AND p.status IN ('approved','executing','done') AND ?>=0 AND json_array_length(p.body,'$.tasks')>?)`,
			p.PlanID, p.Version, root.Scope.ProjectID, root.SourceSeq, p.Ordinal, p.Ordinal).Scan(&ok)
	}
	if err != nil {
		return err
	}
	if !ok {
		return botchat.RefuseTool(botchat.RefusalInvalidAuthorization, botchat.ErrDenied)
	}
	return nil
}

func reloadDelegation(w *store.Writer, root botchat.Grant, d *botchat.Delegation) error {
	old, err := w.BotDelegation(d.ID)
	if errors.Is(err, store.ErrNotFound) {
		return botchat.RefuseTool(botchat.RefusalInvalidDelegation, err)
	}
	if err != nil {
		return err
	}
	kind := string(root.Kind)
	if old.ParentID != "" {
		kind = "delegate"
	}
	if old.SourceKind != kind || old.SourceSeq != root.SourceSeq || root.Kind == botchat.GrantPlanApproved && (root.Plan == nil || old.TaskIndex == nil || *old.TaskIndex != root.Plan.Task.Ordinal) {
		return botchat.RefuseTool(botchat.RefusalInvalidDelegation, botchat.ErrDenied)
	}
	var scope botchat.Scope
	if err := json.Unmarshal(old.Scope, &scope); err != nil {
		return err
	}
	assignee := botchat.Assignee{}
	if strings.HasPrefix(old.Assignee, "bot:") {
		assignee.BotID = strings.TrimPrefix(old.Assignee, "bot:")
	} else if strings.HasPrefix(old.Assignee, "helper:") {
		assignee.HelperID = strings.TrimPrefix(old.Assignee, "helper:")
	} else {
		return botchat.RefuseTool(botchat.RefusalInvalidDelegation, botchat.ErrDenied)
	}
	*d = botchat.Delegation{ID: old.DelegationID, MessageID: old.MessageID, ParentID: old.ParentID, GrantID: root.ID,
		IssuerBotID: strings.TrimPrefix(old.Issuer, "bot:"), Assignee: assignee, Scope: botchat.ProjectScope{ProjectID: old.ProjectID, Scope: scope},
		ExpiresAt: time.UnixMilli(old.ExpiresAt), Revision: old.Revision, State: botchat.DelegationState(old.State)}
	return nil
}

// CheckDelegate and Delegate can be called from a leadagent.BotToolHandler.
// The step writer owns the transaction, so neither acquires Service.mu.
func (b *BotBridge) CheckDelegate(ctx context.Context, w *store.Writer, bt tool.BotTurn, args *botchat.DelegateArgs) error {
	_, err := b.AuthorizeDelegate(ctx, w, bt, args)
	if err != nil {
		return err
	}
	r := delegateRequest(bt, args)
	if err := normalizeRequest(&r); err != nil {
		return botchat.RefuseTool(botchat.RefusalInvalidArguments, err)
	}
	if _, err = b.s.runtime(); err != nil {
		return botchat.RefuseTool(botchat.RefusalRuntimeUnavailable, err)
	}
	return nil
}

func delegateRequest(bt tool.BotTurn, args *botchat.DelegateArgs) Request {
	return Request{ProjectID: bt.Policy.ProjectID, ThreadID: bt.ConversationID, SourceSeq: bt.Policy.Generation,
		TopicID: args.TopicID, PlanID: args.PlanID, Title: args.Title, Goal: args.Brief, Acceptance: args.Acceptance,
		Helper: args.Helper, Kind: args.Kind, Verify: args.Verify, DependsOn: args.DependsOn, ReviewTaskID: args.ReviewTaskID}
}

type BotWorkReceipt struct {
	TaskID       string `json:"task_id"`
	DelegationID string `json:"delegation_id"`
	MessageID    string `json:"message_id"`
}

func (b *BotBridge) Delegate(ctx context.Context, w *store.Writer, bt tool.BotTurn, ordinal int, args *botchat.DelegateArgs) (BotWorkReceipt, error) {
	var out BotWorkReceipt
	a, err := b.AuthorizeDelegate(ctx, w, bt, args)
	if err != nil || ordinal < 0 {
		return out, botchat.ErrDenied
	}
	c, err := w.Conversation(bt.ConversationID)
	if err != nil || c.BotID != bt.Policy.BotID || c.ArchivedAt != 0 {
		return out, botchat.ErrDenied
	}
	// The turn-start event has a globally unique sequence, even if two
	// otherwise independent turns use the same source input high-water mark.
	var seq int64
	err = w.Tx().QueryRowContext(ctx, `SELECT seq FROM events WHERE type=? AND thread_id=? AND json_extract(payload,'$.turn_no')=?`,
		event.BotTurnStarted, c.ThreadID, bt.TurnNo).Scan(&seq)
	if err != nil {
		return out, botchat.ErrDenied
	}
	r := delegateRequest(bt, args)
	r.ThreadID, r.SourceSeq, r.Index = c.ThreadID, seq, ordinal
	return b.createWork(ctx, w, c, a, r, b.options.MarkAgentWork)
}

func (b *BotBridge) create(ctx context.Context, w *store.Writer, c store.Conversation, a botchat.Authorization, r Request) (BotWorkReceipt, error) {
	return b.createWork(ctx, w, c, a, r, nil)
}

func (b *BotBridge) createWork(ctx context.Context, w *store.Writer, c store.Conversation, a botchat.Authorization, r Request, mark func(*store.Writer, string, string) (bool, error)) (BotWorkReceipt, error) {
	var out BotWorkReceipt
	if err := normalizeRequest(&r); err != nil {
		return out, err
	}
	if _, err := b.s.runtime(); err != nil {
		return out, err
	}
	var oldBot string
	err := w.Tx().QueryRowContext(ctx, `SELECT a.id,COALESCE(a.bot_id,''),COALESCE(a.delegation_id,''),COALESCE(d.message_id,'')
	 FROM auto_work a LEFT JOIN bot_delegations d ON d.id=a.delegation_id WHERE a.thread_id=? AND a.first_seq=? AND a.idx=?`, r.ThreadID, r.SourceSeq, r.Index).
		Scan(&out.TaskID, &oldBot, &out.DelegationID, &out.MessageID)
	if err == nil {
		if oldBot != a.Perms.BotID || out.DelegationID == "" || out.MessageID == "" {
			return BotWorkReceipt{}, botchat.ErrDenied
		}
		return out, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	out = BotWorkReceipt{TaskID: ids.New(), DelegationID: ids.New(), MessageID: ids.New()}
	issuer := "bot:" + a.Perms.BotID
	scope, err := json.Marshal(a.NewScope)
	if err != nil {
		return out, err
	}
	d := event.BotDelegationPayload{DelegationID: out.DelegationID, MessageID: out.MessageID, Issuer: issuer, Assignee: "helper:" + r.Helper,
		BotID: a.Perms.BotID, ProjectID: r.ProjectID, SourceKind: string(a.Grant.Kind), SourceSeq: a.Grant.SourceSeq, Scope: scope,
		ExpiresAt: a.Deadline.UnixMilli(), Revision: 1, State: string(botchat.DelegationActive)}
	if len(a.Chain) > 0 {
		d.ParentID, d.SourceKind = a.Chain[len(a.Chain)-1].ID, "delegate"
	}
	if a.PlanTask != nil {
		d.TaskIndex = &a.PlanTask.Ordinal
	}
	base := event.New(event.MessageAssistant, issuer, c.ThreadID, event.MessagePayload{MessageID: out.MessageID, Content: r.Goal, TopicID: r.TopicID})
	base.TS, base.TaskID = a.Now.UnixMilli(), out.TaskID
	// Create the task before writing the card, so its about link is real.
	id := out.TaskID
	if err := b.s.register(ctx, w, r, &id); err != nil {
		return out, err
	}
	if id != out.TaskID {
		return out, botchat.ErrDenied
	}
	summary := botchat.MessageSummary(r.Title)
	if summary == "" {
		summary = botchat.MessageSummary(r.Goal)
	}
	flags, err := json.Marshal(botchat.MessageFlags{Summary: summary})
	if err != nil {
		return out, err
	}
	if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{MessageID: out.MessageID, ConversationID: c.ID, Kind: "delegate", Origin: "bot", From: issuer,
		QuoteID: a.QuoteID, Flags: flags, About: []event.BotObject{{Type: "task", ID: id}}}); err != nil {
		return out, err
	}
	ev := event.New(event.BotDelegationPut, issuer, c.ThreadID, d)
	ev.TS = base.TS
	if _, err := w.Append(ev); err != nil {
		return out, err
	}
	p := botPolicy{Turn: a.Turn, Root: a.Grant, Targets: a.Targets, Directory: a.Directory, PlanTask: a.PlanTask, Scope: *a.NewScope, AutoMerge: a.Perms.AutoMerge}
	policy, err := json.Marshal(p)
	if err != nil {
		return out, err
	}
	ev = event.New(event.BotAutoWorkAssigned, issuer, c.ThreadID, event.BotAutoWorkAssignedPayload{TaskID: id, BotID: d.BotID, DelegationID: d.DelegationID, Policy: policy})
	ev.TS, ev.TaskID = base.TS, id
	if _, err := w.Append(ev); err != nil {
		return out, err
	}
	if r.ReviewTaskID != "" && mark == nil {
		return BotWorkReceipt{}, botchat.ErrDenied
	}
	if mark != nil {
		marked, err := mark(w, id, r.Helper)
		if err != nil {
			return BotWorkReceipt{}, err
		}
		var protocol string
		if err := w.Tx().QueryRowContext(ctx, `SELECT execution_protocol FROM auto_work WHERE id=?`, id).Scan(&protocol); err != nil {
			return BotWorkReceipt{}, err
		}
		if r.ReviewTaskID != "" && !marked {
			return BotWorkReceipt{}, botchat.ErrDenied
		}
		if marked && protocol != store.BotAgentWorkProtocol || !marked && protocol != "" {
			return BotWorkReceipt{}, store.ErrBotConflict
		}
	}
	return out, b.s.teamChange(w, c, d.BotID, id, "queued")
}

func (s *Service) teamChange(w *store.Writer, c store.Conversation, botID, taskID, why string) error {
	_, err := w.Append(event.New(event.BotTeamChanged, event.ActorSystem, c.ThreadID, event.BotTeamChangedPayload{BotID: botID, TaskID: taskID, ConversationID: c.ID, Reason: why}))
	return err
}

func (s *Service) syncTeam(ctx context.Context, w *store.Writer, id, why string) error {
	if !s.log.Store.BotChatEnabled() {
		return nil
	}
	var bot string
	if err := w.Tx().QueryRowContext(ctx, `SELECT COALESCE(bot_id,'') FROM auto_work WHERE id=?`, id).Scan(&bot); err != nil {
		return err
	}
	if bot == "" {
		return nil
	}
	c, err := w.BotMainConversation(bot)
	if err != nil {
		return err
	}
	if c.ArchivedAt != 0 {
		return nil
	}
	return s.teamChange(w, c, bot, id, why)
}

func (s *Service) syncWork(ctx context.Context, w *store.Writer, id string, review bool) error {
	if !s.log.Store.BotChatEnabled() {
		return nil
	}
	router := &botchat.Router{}
	if s.bot != nil && s.bot.options.Router != nil {
		router = s.bot.options.Router
	}
	return router.SyncWorkTodos(ctx, w, id, review)
}

func (s *Service) reportWork(w *store.Writer, j job, state, text string, r *guestwork.Result, needsReview bool) error {
	c, err := w.BotMainConversation(j.Bot)
	if err != nil {
		return err
	}
	if c.ArchivedAt != 0 {
		return nil
	}
	why := "state"
	if state == StateRunning {
		why = "running"
	} else if state == StateDone && j.Protocol == store.BotAgentWorkProtocol && r != nil && r.Changes > 0 &&
		s.bot != nil && s.bot.options.ResolveAgentResult != nil {
		// The Hub commits completion only after the verified artifact transfer.
		// Invalidate the task by ID; never put either host path on the wire.
		why = "artifact_ready"
	}
	if err := s.teamChange(w, c, j.Bot, j.ID, why); err != nil {
		return err
	}
	if state == StateRunning {
		return nil
	}
	body, _ := botchat.SplitHelperOutput(text)
	var summary string
	if j.Protocol != store.BotAgentWorkProtocol {
		summary = botchat.MessageSummary(body)
	}
	if body == "" {
		body = stateLabel(state) + "。"
	}
	if r != nil {
		body += fmt.Sprintf("\n\n改动 %d 个文件。", r.Changes)
		if j.Protocol != store.BotAgentWorkProtocol {
			clean, _ := botchat.SplitHelperOutput(r.Summary)
			if clean != "" {
				body += "\n\n" + clip(clean, 1800)
			}
			summary = botchat.MessageSummary(clean)
		}
	}
	notice := stateLabel(state) + "，无需跟进"
	switch {
	case state == StateDone && needsReview:
		state, notice = store.TaskReportReviewRequired, store.TaskReportReviewNotice
	case state == StateDone && why == "artifact_ready":
		notice = "执行已验证，等待改动审查；暂不需要跟进"
	case state == StateFailed || state == StateBlocked || state == StateInterrupted:
		notice = stateLabel(state) + "，查看卡片判断是否需要处理或请老板决定"
	case state == StateMerged:
		notice = "已合并到项目，无需跟进"
	}
	if j.Protocol == store.BotAgentWorkProtocol {
		kind := store.TaskReportStatus
		if r != nil && (state == StateDone || state == store.TaskReportReviewRequired) {
			kind = store.TaskReportResult
		}
		return w.AppendAgentTaskReport(c, j.ID, state, body, summary, notice, false, kind)
	}
	return w.AppendTaskReport(c, j.ID, state, body, summary, notice, false)
}

// checkJob checks the job's immutable acceptance ceiling against current
// directory generation, root, project, policy, and all delegation revisions.
func (b *BotBridge) checkJob(ctx context.Context, w *store.Writer, j job, stage botchat.Stage, op botchat.Operation, reviewed bool) error {
	return b.authorizeJob(ctx, w, j, stage, op, reviewed, "", nil)
}

func (b *BotBridge) authorizeJob(ctx context.Context, w *store.Writer, j job, stage botchat.Stage, op botchat.Operation, reviewed bool,
	action botchat.AgentAction, out *AgentJobAuthority) error {
	if !b.enabled() || j.Delegation == "" {
		return botchat.ErrDenied
	}
	var snap botPolicy
	if json.Unmarshal([]byte(j.Policy), &snap) != nil {
		return botchat.ErrDenied
	}
	p, err := b.effective(ctx, w, j.Bot)
	if err != nil || p.ProjectID != j.Project || p.Version != snap.Turn.PermVersion {
		return botchat.ErrDenied
	}
	g, err := directoryGrant(ctx, w, j.Project)
	if err != nil || g.Epoch != j.Epoch {
		return botchat.ErrDenied
	}
	var state, status, protocol string
	if err := w.Tx().QueryRowContext(ctx, `SELECT a.state,t.status,a.execution_protocol FROM auto_work a JOIN tasks t ON t.id=a.id WHERE a.id=? AND a.delegation_id=?`, j.ID, j.Delegation).Scan(&state, &status, &protocol); err != nil {
		return err
	}
	if action != "" {
		if protocol != store.BotAgentWorkProtocol || out == nil {
			return botchat.ErrDenied
		}
		out.Agent, err = agentJobState(w, j, state, status, action)
		if err != nil {
			return err
		}
	} else {
		switch stage {
		case botchat.StageStart:
			if !(state == StateQueued && status == event.TaskPlanned || state == StateRunning && status == event.TaskRunning) {
				return botchat.ErrDenied
			}
		case botchat.StageDelivery:
			if state != StateRunning || status != event.TaskRunning || (protocol == store.BotAgentWorkProtocol && op == botchat.OpAutoMerge) {
				return botchat.ErrDenied
			}
		case botchat.StageMerge:
			if state != StateDone || status != event.TaskDone || protocol != store.BotAgentWorkProtocol || op != botchat.OpAutoMerge {
				return botchat.ErrDenied
			}
		default:
			return botchat.ErrDenied
		}
	}
	if protocol == store.BotAgentWorkProtocol {
		if ok, _, err := conflictDelegation(w, j, time.Now()); err != nil || !ok {
			return errors.Join(botchat.ErrDenied, err)
		}
	}
	leaf := botchat.Delegation{ID: j.Delegation}
	if err := reloadDelegation(w, snap.Root, &leaf); err != nil {
		return err
	}
	// The snapshot caps the job's authority; authorization below uses the
	// live chain. Steer separately compares proposed changes to the live leaf.
	if leaf.Assignee.HelperID != j.Helper || !botchat.ScopeWithin(leaf.Scope.Scope, snap.Scope) {
		return botchat.ErrDenied
	}
	chain := []botchat.Delegation{leaf}
	if leaf.ParentID != "" {
		chain = append([]botchat.Delegation{{ID: leaf.ParentID}}, chain...)
	}
	a := botchat.Authorization{Now: time.Now(), Stage: stage, Operation: op, Turn: snap.Turn, Perms: p, Grant: snap.Root, Chain: chain,
		Directory: snap.Directory, ProjectID: j.Project, Targets: snap.Targets, Assignee: leaf.Assignee, PlanTask: snap.PlanTask}
	if op != botchat.OpAutoMerge {
		if err := b.checkAuthorization(ctx, w, &a, j.Verify); err != nil {
			return err
		}
		if out != nil {
			out.Directory, out.Identity, out.Epoch = g.Directory, g.Identity, g.Epoch
			out.ExpiresAt = a.Grant.ExpiresAt
			if expiry := a.Directory.ExpiresAt; !expiry.IsZero() && expiry.Before(out.ExpiresAt) {
				out.ExpiresAt = expiry
			}
			for _, d := range a.Chain {
				if d.ExpiresAt.Before(out.ExpiresAt) {
					out.ExpiresAt = d.ExpiresAt
				}
			}
			if !out.ExpiresAt.After(time.Now()) || !filepath.IsAbs(g.Directory) || g.Identity == "" {
				return botchat.ErrDenied
			}
		}
		return nil
	}
	if !snap.AutoMerge || !slices.Contains(snap.Root.Scope.Operations, botchat.OpAutoMerge) {
		return botchat.ErrDenied
	}
	if err := b.checkAuthorizationFacts(ctx, w, &a, j.Verify); err != nil {
		return err
	}
	settings, err := botSettings(ctx, w)
	if err != nil {
		return err
	}
	a.Rules.GlobalMerge = settings.AutoMerge
	a.Rules.MergeGateOK = reviewed && a.Rules.MergeGateOK
	return botchat.Authorize(a)
}

const (
	AgentJobLaunch  botchat.AgentAction = "launch"
	AgentJobRecover botchat.AgentAction = "recover"
	agentJobPublish botchat.AgentAction = "publish_branch"
)

// AgentJobAuthority is valid only inside the writer that resolved it. The
// runtime must still check the exact session, lease and intent before sending.
type AgentJobAuthority struct {
	Directory, Identity, Epoch string
	ExpiresAt                  time.Time
	Agent                      store.AgentRef
}

// AuthorizeAgentJob resolves policy and directory authority for a P3 action
// in the caller's writer. It never starts work, sends frames or opens a writer.
func (b *BotBridge) AuthorizeAgentJob(ctx context.Context, w *store.Writer, taskID string, action botchat.AgentAction) (AgentJobAuthority, error) {
	if w == nil || !b.enabled() || !b.s.log.Store.BotAgentsEnabled() || action == "" || action == agentJobPublish || action == agentJobRework {
		return AgentJobAuthority{}, botchat.ErrDenied
	}
	j, err := readJob(w.Tx().QueryRowContext(ctx, `SELECT `+jobCols+` FROM auto_work WHERE id=?`, taskID))
	if err != nil || j.Protocol != store.BotAgentWorkProtocol {
		return AgentJobAuthority{}, botchat.ErrDenied
	}
	stage := botchat.StageStart
	if action == botchat.AgentMCP || action == botchat.AgentInterrupt {
		stage = botchat.StageDelivery
	}
	var out AgentJobAuthority
	if err := b.authorizeJob(ctx, w, j, stage, botchat.OpExecute, false, action, &out); err != nil {
		return AgentJobAuthority{}, err
	}
	return out, nil
}

// AuthorizeBlockedAgentStop admits a user's stop for blocked P3 work whose
// grant expired or whose session never bound. It holds no lease, so the stop
// cannot reach a live writer; the scheduler still fences the copy pin.
func (b *BotBridge) AuthorizeBlockedAgentStop(ctx context.Context, w *store.Writer, ref store.AgentRef) error {
	if w == nil || !b.enabled() || !b.s.log.Store.BotAgentsEnabled() {
		return botchat.ErrDenied
	}
	j, err := readJob(w.Tx().QueryRowContext(ctx, `SELECT `+jobCols+` FROM auto_work WHERE id=?`, ref.TaskID))
	if err != nil || j.Protocol != store.BotAgentWorkProtocol || j.State != StateBlocked {
		return botchat.ErrDenied
	}
	a, err := w.AgentForTask(j.ID)
	if err != nil || a.ID != ref.ID || a.BotID != j.Bot || a.ProjectID != j.Project || a.DelegationID != j.Delegation ||
		a.HelperID != j.Helper || a.RuntimeEpoch <= 0 || a.CopyID == "" || slices.Contains([]string{"stopped", "ended", "closed"}, a.State) {
		return botchat.ErrDenied
	}
	var live bool
	if err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_work_leases WHERE task_id=? AND state<>'released')`, j.ID).Scan(&live); err != nil {
		return err
	}
	if live {
		return botchat.ErrDenied
	}
	return nil
}

func agentJobState(w *store.Writer, j job, state, status string, action botchat.AgentAction) (store.AgentRef, error) {
	queued := state == StateQueued && status == event.TaskPlanned
	running := state == StateRunning && status == event.TaskRunning
	interrupted := state == StateInterrupted && status == event.TaskBlocked
	a, err := w.AgentForTask(j.ID)
	if action == AgentJobLaunch && queued && errors.Is(err, store.ErrNotFound) {
		return store.AgentRef{}, nil
	}
	if err != nil || a.TaskID != j.ID || a.ProjectID != j.Project || a.BotID != j.Bot || a.DelegationID != j.Delegation ||
		a.HelperID != j.Helper || a.RuntimeEpoch <= 0 || a.CopyID == "" {
		return store.AgentRef{}, botchat.ErrDenied
	}
	bound := a.SessionIncarnation > 0 && a.ACPSessionID != ""
	var allow bool
	switch action {
	case AgentJobLaunch:
		allow = (queued || running) && a.State == "starting" && a.SessionIncarnation == 0 && a.ACPSessionID == ""
	case AgentJobRecover:
		allow = (queued || running || interrupted) && (a.State == "interrupted" || a.State == "recovering")
	case agentJobPublish:
		allow = bound && state == StateDone && status == event.TaskDone && a.State == "ended"
	case agentJobRework:
		// Only ReworkAuthority exposes this case, after checking a rework
		// intent and its exact phase against the live execution generation.
		allow = bound && state == StateDone && status == event.TaskDone && (a.State == "ended" || a.State == "running")
	case botchat.AgentSend, botchat.AgentSteer, botchat.AgentStop:
		allow = bound && (queued || running || interrupted) && slices.Contains([]string{"ready", "running", "idle", "waiting_quota", "waiting_answer", "recovering", "interrupted"}, a.State)
	case botchat.AgentPrompt:
		allow = bound && (queued || running) && slices.Contains([]string{"ready", "running", "idle", "waiting_answer", "recovering"}, a.State)
	case botchat.AgentMCP, botchat.AgentInterrupt:
		allow = bound && (queued || running) && slices.Contains([]string{"ready", "running", "waiting_answer", "recovering"}, a.State)
	}
	if !allow {
		return store.AgentRef{}, botchat.ErrDenied
	}
	return a, nil
}

// WithBotMergeAuthority rechecks the live directory, confirmed task,
// exact candidate and the original/live automatic-merge intersection in the
// writer guarding the side effect. Manual authority is not handled here.
func (b *BotBridge) WithBotMergeAuthority(ctx context.Context, e DeliveryEntry, p PreparedDelivery, review DeliveryReview, apply func() error) error {
	if !b.enabled() || !validDeliveryTarget(e) || e.ManualApprovalID != "" || apply == nil || !review.HardGateOK || !review.IndependentOK || !review.Verified {
		return botchat.ErrDenied
	}
	j, err := b.s.job(ctx, e.TaskID)
	if err != nil || j.Project != e.ProjectID || j.Epoch != e.DirectoryEpoch {
		return botchat.ErrDenied
	}
	_, err = b.s.log.Write(ctx, func(w *store.Writer) error {
		c, err := readMergeApplyIntent(w, e, p, review)
		if err != nil {
			return err
		}
		if _, rework, err := w.BotReworkDelivery(c.TaskID, c.Revision); err != nil {
			return err
		} else if rework {
			return botchat.ErrDenied
		}
		if c.ManualReviewAfter > 0 {
			return ErrDeliveryTreeMismatch
		}
		// An owner's enqueue intent must never silently fall back to auto if
		// the caller has not hydrated its candidate-bound approval.
		if _, err = w.LatestManualMergeIntent(c.TaskID, c.Revision); err == nil {
			return ErrDeliveryTreeMismatch
		} else if !errors.Is(err, store.ErrNotFound) {
			return botchat.ErrDenied
		}
		current, err := b.effective(ctx, w, j.Bot)
		if err != nil || current.Version != review.PolicyVersion {
			return botchat.ErrDenied
		}
		if err = b.checkJob(ctx, w, j, botchat.StageMerge, botchat.OpAutoMerge, true); err != nil {
			return err
		}
		g, err := directoryGrant(ctx, w, j.Project)
		if err != nil || g.Epoch != e.DirectoryEpoch {
			return botchat.ErrDenied
		}
		if err = checkStoreMergePreparation(ctx, w, e, p, review, g); err != nil {
			return err
		}
		if err = b.s.checkHostDirectory(ctx, g); err != nil {
			return err
		}
		return apply()
	})
	return err
}

func readMergeApplyIntent(w *store.Writer, e DeliveryEntry, p PreparedDelivery, review DeliveryReview) (store.MergeCandidate, error) {
	// Both automatic and manual effects recheck this inside the final writer;
	// a cached approval or the first manual writer's consume is not authority.
	if err := w.CheckDeliveryUnfrozen(e.TaskID, e.Revision); err != nil {
		return store.MergeCandidate{}, errors.Join(botchat.ErrDenied, err)
	}
	c, err := w.MergeCandidate(e.TaskID, e.Revision)
	if err != nil || c.State != MergeApplying || c.Version != e.Version || c.SourceBaseOID != e.SourceBaseOID || c.ProjectID != e.ProjectID || c.CopyID != e.CopyID || c.SourceCheckpointSeq != e.SourceCheckpointSeq || c.TargetRef != e.TargetRef || c.CandidateOID != e.CandidateOID || c.SourceTreeOID != e.SourceTreeOID || c.BranchRef != e.BranchRef || c.RuntimeEpoch != e.RuntimeEpoch || c.ManifestDigest != e.ManifestDigest || c.ExpectedTargetOID != p.TargetOID || c.ExpectedResultOID != p.ResultOID || c.ReviewSeq != review.Seq || c.PolicyVersion != review.PolicyVersion {
		return c, botchat.ErrDenied
	}
	if c.CandidateTreeOID != p.ResultTreeOID || c.ManualReviewAfter != e.ManualReviewAfter || c.RetryReviewAfter != e.RetryReviewAfter {
		return c, ErrDeliveryTreeMismatch
	}
	return c, nil
}

type storeManualMergeApprovalWriter struct{ *store.Writer }

func (w storeManualMergeApprovalWriter) ManualMergeApproval(id string) (botchat.ManualMergeApproval, error) {
	return botchat.ReadManualMergeApproval(w.Writer, id)
}

// WithManualMergeAuthority is the manual arm of DeliveryBackend.WithApplyAuthority.
// The caller holds the delivery lock and supplies the trusted journal entry
// identity. It must not fall back to automatic authority or nest a writer.
func (b *BotBridge) WithManualMergeAuthority(ctx context.Context, e DeliveryEntry, p PreparedDelivery, review DeliveryReview, mergeEntryID string, apply func() error) error {
	if !b.enabled() || !validDeliveryTarget(e) {
		return botchat.ErrManualMergeNeedsReview
	}
	return withManualMergeApproval(e, p, review, mergeEntryID, func(fn func(ManualMergeApprovalWriter) error) error {
		_, err := b.s.log.Write(ctx, func(w *store.Writer) error {
			c, err := readMergeApplyIntent(w, e, p, review)
			if err != nil {
				return errors.Join(botchat.ErrManualMergeNeedsReview, err)
			}
			if err := w.CheckBotReworkWriteback(c, e.ManualApprovalID); err != nil {
				return errors.Join(botchat.ErrManualMergeNeedsReview, err)
			}
			if c.ManualReviewAfter > 0 {
				intent, err := w.LatestManualMergeIntent(c.TaskID, c.Revision)
				if err != nil || intent.Version <= c.ManualReviewAfter || intent.ID != e.ManualApprovalID {
					return errors.Join(botchat.ErrManualMergeNeedsReview, err)
				}
			}
			var botID string
			if err := w.Tx().QueryRowContext(ctx, `SELECT a.bot_id FROM auto_work a JOIN tasks t ON t.id=a.id
				WHERE a.id=? AND a.project_id=? AND a.epoch=? AND a.execution_protocol=? AND a.state=? AND t.status=?`,
				e.TaskID, e.ProjectID, e.DirectoryEpoch, store.BotAgentWorkProtocol, StateDone, event.TaskDone).Scan(&botID); err != nil {
				return botchat.ErrManualMergeNeedsReview
			}
			bot, err := w.Bot(botID)
			if err != nil || bot.Kind != "lead" || bot.ArchivedAt != 0 || bot.ProjectID != e.ProjectID || bot.PermVersion != review.PolicyVersion {
				return botchat.ErrManualMergeNeedsReview
			}
			g, err := directoryGrant(ctx, w, e.ProjectID)
			if err != nil || g.Epoch != e.DirectoryEpoch {
				return botchat.ErrManualMergeNeedsReview
			}
			if err = checkStoreMergePreparation(ctx, w, e, p, review, g); err != nil {
				return err
			}
			if err = b.s.checkHostDirectory(ctx, g); err != nil {
				return err
			}
			if e.TargetRef != "" {
				if actual, err := exactTarget(ctx, g.Directory, e.TargetRef); err != nil || actual != p.TargetOID {
					return errors.Join(ErrDeliveryMoved, err)
				}
				if err := checkCandidateBranch(ctx, g.Directory, e); err != nil {
					return errors.Join(botchat.ErrManualMergeNeedsReview, err)
				}
				if err := verifyGitDeliveryTree(ctx, g.Directory, p.ResultOID, p.ResultTreeOID); err != nil {
					return err
				}
			}
			return fn(storeManualMergeApprovalWriter{w})
		})
		return err
	}, apply)
}

func botSettings(ctx context.Context, w *store.Writer) (HelperSettings, error) {
	out := defaultSettings()
	var raw string
	err := w.Tx().QueryRowContext(ctx, `SELECT value FROM settings WHERE key=?`, helpersKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal([]byte(raw), &out)
}

func (s *Service) canReview(ctx context.Context, j job) bool {
	if j.Delegation == "" {
		return s.Settings(ctx).AutoMerge
	}
	if !s.bot.enabled() {
		return false
	}
	// This is only a preflight; no host effect can use this simulated review.
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		return s.bot.checkJob(ctx, w, j, botchat.StageDelivery, botchat.OpAutoMerge, true)
	})
	return err == nil
}

func (s *Service) finishMerge(ctx context.Context, j job, g grant, branch, commit, reason string, r guestwork.Result) error {
	if j.Delegation == "" {
		return s.mergeNow(ctx, j, g, branch, r)
	}
	if !s.bot.enabled() {
		return botchat.ErrDenied
	}
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		if err := s.bot.checkJob(ctx, w, j, botchat.StageDelivery, botchat.OpAutoMerge, true); err != nil {
			return err
		}
		if err := s.checkHostDirectory(ctx, g); err != nil {
			return err
		}
		if branch != "" {
			if !validCommit.MatchString(commit) {
				return botchat.ErrDenied
			}
			actual, err := git(ctx, g.Directory, nil, nil, "rev-parse", "--verify", "refs/heads/"+branch)
			if err != nil || strings.TrimSpace(string(actual)) != commit {
				return botchat.ErrDenied
			}
			// Merge the reviewed object, never a mutable reference.
			if err := mergeRef(ctx, g.Directory, commit); err != nil {
				return err
			}
		} else if err := s.mergeNow(ctx, j, g, branch, r); err != nil {
			return err
		}
		return s.writeWorkState(ctx, w, j, StateMerged, reason, &r, false)
	})
	return err
}

var validCommit = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)

func (s *Service) checkHostDirectory(ctx context.Context, g grant) error {
	id, err := s.identify(ctx, g.Directory)
	if err != nil || id != g.Identity {
		return errors.New("项目目录身份已变化，没有写回")
	}
	return nil
}
