package autowork

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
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
	if err != nil || row.ArchivedAt != 0 || row.Kind != "lead" {
		return botchat.BotPerms{}, botchat.ErrDenied
	}
	p, err := b.options.Permissions(ctx, row)
	if err != nil || !p.Active || p.BotID != row.ID || p.ProjectID != row.ProjectID || p.Version != row.PermVersion {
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
		if err := w.Tx().QueryRowContext(ctx, q, ref.ID).Scan(&actual); err != nil || actual != a.ProjectID {
			return botchat.ErrScopeConflict
		}
		a.Objects[ref] = actual
	}
	return nil
}

// AuthorizeDelegate is the C hook for a lead -> helper tool call.
func (b *BotBridge) AuthorizeDelegate(ctx context.Context, w *store.Writer, bt tool.BotTurn, args *botchat.DelegateArgs) (botchat.Authorization, error) {
	var a botchat.Authorization
	if !b.enabled() || args == nil || args.Helper == "" || args.To != "" || b.options.ResolveDelegate == nil {
		return a, botchat.ErrDenied
	}
	if len(bt.Policy.ApprovalSeqs) == 0 && !tool.HasBotInstruction(ctx, w, bt) {
		return a, botchat.ErrDenied
	}
	var err error
	a, err = b.options.ResolveDelegate(ctx, w, bt, args)
	if err != nil || a.Grant.ID != args.AuthorizationID || a.ProjectID != bt.Policy.ProjectID {
		return a, botchat.ErrDenied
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
		return a, botchat.ErrDenied
	}
	a.Now, a.Stage, a.Operation = time.Now(), botchat.StageTool, botchat.OpDelegate
	a.Assignee = botchat.Assignee{HelperID: args.Helper}
	a.NewScope, a.Deadline, a.QuoteID = &args.Scope, time.UnixMilli(args.Deadline), args.QuoteID
	if !slices.Contains(args.Scope.Operations, botchat.OpExecute) {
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
		return a, botchat.ErrDenied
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
	if err != nil || a.Grant.SourceSeq <= g.Since || a.Directory.Epoch != BotDirectoryEpoch(g.Epoch) {
		return botchat.ErrDenied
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
			return botchat.ErrDenied
		}
		err = w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages b JOIN messages m ON m.id=b.id
		 JOIN bot_inbox i ON i.message_id=b.id JOIN messages r ON r.id=COALESCE(m.original_message_id,m.id)
		 JOIN events e ON e.seq=r.event_seq WHERE b.message_seq=? AND b.id=? AND r.id=? AND b.origin='user'
		 AND b.sender='user' AND b.kind NOT IN ('steer','stop') AND LENGTH(TRIM(r.content))>0 AND i.recipient=? AND i.copy=0 AND i.authority='instruction' AND e.actor='user' AND e.type='message.user' AND e.seq>?)`,
			root.SourceSeq, root.User.DeliveryID, root.User.RootID, "bot:"+root.BotID, since).Scan(&ok)
	case botchat.GrantPlanApproved:
		if root.Plan == nil {
			return botchat.ErrDenied
		}
		p := root.Plan.Task
		err = w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plans p JOIN events e ON e.seq=p.approved_seq
		 WHERE p.id=? AND p.version=? AND p.project_id=? AND e.seq=? AND e.type='plan.approved' AND e.actor='user'
		 AND json_extract(e.payload,'$.plan_id')=p.id AND p.status IN ('approved','executing','done') AND ?>=0 AND json_array_length(p.body,'$.tasks')>?)`,
			p.PlanID, p.Version, root.Scope.ProjectID, root.SourceSeq, p.Ordinal, p.Ordinal).Scan(&ok)
	}
	if err != nil || !ok {
		return botchat.ErrDenied
	}
	return nil
}

func reloadDelegation(w *store.Writer, root botchat.Grant, d *botchat.Delegation) error {
	old, err := w.BotDelegation(d.ID)
	if err != nil {
		return err
	}
	kind := string(root.Kind)
	if old.ParentID != "" {
		kind = "delegate"
	}
	if old.SourceKind != kind || old.SourceSeq != root.SourceSeq || root.Kind == botchat.GrantPlanApproved && (root.Plan == nil || old.TaskIndex == nil || *old.TaskIndex != root.Plan.Task.Ordinal) {
		return botchat.ErrDenied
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
		return botchat.ErrDenied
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
		return err
	}
	_, err = b.s.runtime()
	return err
}

func delegateRequest(bt tool.BotTurn, args *botchat.DelegateArgs) Request {
	return Request{ProjectID: bt.Policy.ProjectID, ThreadID: bt.ConversationID, SourceSeq: bt.Policy.Generation,
		TopicID: args.TopicID, PlanID: args.PlanID, Title: args.Title, Goal: args.Brief, Acceptance: args.Acceptance,
		Helper: args.Helper, Kind: args.Kind, Verify: args.Verify, DependsOn: args.DependsOn}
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
	return b.create(ctx, w, c, a, r)
}

func (b *BotBridge) create(ctx context.Context, w *store.Writer, c store.Conversation, a botchat.Authorization, r Request) (BotWorkReceipt, error) {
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
	if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{MessageID: out.MessageID, ConversationID: c.ID, Kind: "delegate", Origin: "bot", From: issuer,
		QuoteID: a.QuoteID, About: []event.BotObject{{Type: "task", ID: id}}}); err != nil {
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

func (s *Service) reportWork(ctx context.Context, w *store.Writer, j job, state, text string, r *guestwork.Result) error {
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
	}
	if err := s.teamChange(w, c, j.Bot, j.ID, why); err != nil {
		return err
	}
	if state == StateRunning {
		return nil
	}
	body := fmt.Sprintf("助手任务「%s」：%s", j.Title, text)
	if r != nil {
		body += fmt.Sprintf("\n\n改动 %d 个文件。", r.Changes)
		if r.Summary != "" {
			body += "\n\n" + clip(r.Summary, 1800)
		}
	}
	router := &botchat.Router{}
	if s.bot != nil && s.bot.options.Router != nil {
		router = s.bot.options.Router
	}
	_, err = router.AppendOutput(ctx, w, botchat.Output{ConversationID: c.ID, Actor: botchat.Actor{Kind: botchat.ActorSystem, ID: "system"}, To: "bot:" + j.Bot,
		Kind: botchat.KindReport, Body: body, Presentation: "event", About: []event.BotObject{{Type: "task", ID: j.ID}}})
	return err
}

// checkJob checks the job's immutable acceptance ceiling against current
// directory generation, root, project, policy, and all delegation revisions.
func (b *BotBridge) checkJob(ctx context.Context, w *store.Writer, j job, stage botchat.Stage, op botchat.Operation, reviewed bool) error {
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
	var state, status string
	if err := w.Tx().QueryRowContext(ctx, `SELECT a.state,t.status FROM auto_work a JOIN tasks t ON t.id=a.id WHERE a.id=? AND a.delegation_id=?`, j.ID, j.Delegation).Scan(&state, &status); err != nil {
		return err
	}
	if stage == botchat.StageStart && !(state == StateQueued && status == event.TaskPlanned || state == StateRunning && status == event.TaskRunning) || stage == botchat.StageDelivery && (state != StateRunning || status != event.TaskRunning) {
		return botchat.ErrDenied
	}
	leaf := botchat.Delegation{ID: j.Delegation}
	if err := reloadDelegation(w, snap.Root, &leaf); err != nil {
		return err
	}
	if leaf.Assignee.HelperID != j.Helper || !slices.Equal(leaf.Scope.Operations, snap.Scope.Operations) || !slices.Equal(leaf.Scope.Objects, snap.Scope.Objects) || !slices.Equal(leaf.Scope.Paths, snap.Scope.Paths) {
		return botchat.ErrDenied
	}
	chain := []botchat.Delegation{leaf}
	if leaf.ParentID != "" {
		chain = append([]botchat.Delegation{{ID: leaf.ParentID}}, chain...)
	}
	a := botchat.Authorization{Now: time.Now(), Stage: stage, Operation: op, Turn: snap.Turn, Perms: p, Grant: snap.Root, Chain: chain,
		Directory: snap.Directory, ProjectID: j.Project, Targets: snap.Targets, Assignee: leaf.Assignee, PlanTask: snap.PlanTask}
	if op != botchat.OpAutoMerge {
		return b.checkAuthorization(ctx, w, &a, j.Verify)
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
