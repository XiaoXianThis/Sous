package supervisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/prompts"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/sysmap"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

const (
	botGather = 3 * time.Second
	botSweep  = time.Second
	botBatch  = 32
)

// BotOptions are only supplied by the opted-in desktop binding. Provider and
// Compactor must not hide retries in middleware; this loop meters its own.
type BotOptions struct {
	BindingVersion           string
	CollaborationHourlyLimit int
	Tools                    BotTools
	// AgentTools publishes and revalidates the separately gated lead → agent tools.
	AgentTools BotTools
	// AgentSummaries runs a background refresh loop and returns on cancellation.
	AgentSummaries func(context.Context, *Supervisor)
	// Inbox defaults to the D router on this supervisor's log and clock.
	Inbox BotInbox
	// Permissions resolves effective policy from the bot row and in-memory
	// configuration; it must not reenter Store while the writer is held.
	Permissions func(context.Context, store.Bot) (botchat.BotPerms, error)
	// Roots captures server-resolved directory and authorization roots from the
	// claimed inputs. Only Check may decide whether they still authorize work.
	Roots   func(context.Context, BotTurnContext) (BotRoots, error)
	Replies BotReplies
	// Team returns bounded task/team metadata for exactly one allowed project.
	// Do not return paths, instructions, helper messages, or a synthetic pool.
	Team func(context.Context, string) ([]BotTeamItem, error)
	// Capacity samples scheduler slot limits and occupancy for the allowed project.
	Capacity func(context.Context, store.Bot, int) (configured, free, limit, headroom int, err error)

	// Zero selects production defaults. Gather controls persisted raw signals;
	// chat info uses the delivery route's durable ReadyAt. Negative Gather
	// disables signal batching.
	Gather, Sweep, RetryDelay time.Duration
}

type BotRoots struct {
	DirectoryEpoch int64    `json:"directory_epoch,omitempty"`
	GrantIDs       []string `json:"grant_ids,omitempty"`
	ApprovalSeqs   []int64  `json:"approval_seqs,omitempty"`
}

// BotTurnContext is server-owned, never built from model arguments. The
// authorization generation is the claimed input watermark, not a model ID.
type BotTurnContext struct {
	Authorization botchat.Turn
	Conversation  store.Conversation
	TurnNo        int64
	InputSeq      int64
	SignalIDs     []string
	MessageIDs    []string
}

// BotTools is the C/E boundary. Check must re-resolve live permission, object,
// and grant state under the supplied writer, including on result replay. A
// policy refusal from Check is recorded without running Execute. Execute may
// write events or enqueue deterministic effects under this writer; it must not
// use another Store connection, start external work, or publish before commit.
// An Execute error rolls back both the effect and its ledger entry.
type BotTools interface {
	Specs(context.Context, store.Bot, botchat.TurnMode) ([]provider.ToolSpec, error)
	Check(context.Context, *store.Writer, BotTurnContext, provider.ToolCall) error
	Execute(context.Context, *store.Writer, BotTurnContext, BotStepKey, provider.ToolCall) (BotToolOutcome, error)
}

// BotReplayChecker is optional for an already committed step. It checks
// live authority, without requiring business preconditions the step changed.
// Adapters without it use Check on replay too.
type BotReplayChecker interface {
	CheckReplay(context.Context, *store.Writer, BotTurnContext, BotStepKey, provider.ToolCall) error
}

// BotEffectReconciler is optional. It may only look up a durable receipt
// for an old intent, not retry or publish the action. A missing receipt is
// uncertain, even when the current authorization would allow a fresh action.
type BotEffectReconciler interface {
	Reconcile(context.Context, *store.Writer, BotTurnContext, BotStepKey, provider.ToolCall, string) (BotToolOutcome, bool, error)
}

type BotStepKey struct {
	ConversationID string
	TurnNo         int64
	Ordinal        int
}

type BotToolOutcome struct {
	Content   string
	IsError   bool
	EffectRef string
}

// BotInbox delegates delivery, ready batches and successful input completion
// to D. CompleteInbox runs in the turn writer after appending done.
type BotInbox interface {
	ReadyInbox(context.Context, string, int) ([]store.BotInboxEntry, time.Time, error)
	PendingForBot(context.Context, string, int64) (int, error)
	CompleteInbox(context.Context, *store.Writer, string, string, int64, []string) error
}

// BotReplies writes the final text with D in the same transaction. If ReplyToID
// is set, the message must link it and record the actual reply receipt.
type BotReplies interface {
	AppendBotTurnReply(context.Context, *store.Writer, BotReply) error
}

type BotReplyFunc func(context.Context, *store.Writer, BotReply) error

func (f BotReplyFunc) AppendBotTurnReply(ctx context.Context, w *store.Writer, r BotReply) error {
	return f(ctx, w, r)
}

type BotReply struct {
	Turn                           BotTurnContext
	MessageID, Text, To, ReplyToID string
	ReplyToSeq, At                 int64
}

type botInput struct {
	ID        string `json:"id"`
	Seq       int64  `json:"seq"`
	Signal    bool   `json:"signal,omitempty"`
	Version   int64  `json:"version,omitempty"`
	Authority string `json:"authority,omitempty"`
	Copy      bool   `json:"copy,omitempty"`
}

type botCandidate struct {
	botInput
	conv          string
	ready         int64
	human, urgent bool
	gather        bool
	control       bool
	retryOf       int64
	collaboration string
}

type botSnapshot struct {
	Collaboration          string           `json:"collaboration,omitempty"`
	CollaborationInboxItem *store.InboxItem `json:"collaboration_inbox_item,omitempty"`
	ProfileVersion         int64            `json:"profile_version"`
	RetryOf                int64            `json:"retry_of,omitempty"`
	SegmentSeq             int64            `json:"segment_seq,omitempty"`
	Through                int64            `json:"through"`
	Tail                   string           `json:"tail"`
	RequestHash            string           `json:"request_hash"`
	PermissionsHash        string           `json:"permissions_hash"`
	DraftID                string           `json:"draft_id"`
	Roots                  BotRoots         `json:"roots"`
	Delegations            map[string]int64 `json:"delegations,omitempty"`
}

type botWork struct {
	bot             store.Bot
	conv            store.Conversation
	turn            event.BotTurnStartedPayload
	inputs          []botInput
	messages        []store.ConversationMessage
	snapshot        botSnapshot
	req             provider.Request
	head, protected int
	memoryIDs       []string
	// cause and httpStatus are set only for a model_failed end.
	cause      string
	httpStatus int
}

func (b botWork) context() BotTurnContext {
	t := BotTurnContext{Conversation: b.conv, TurnNo: b.turn.TurnNo, InputSeq: b.turn.InputSeq,
		Authorization: botchat.Turn{Mode: botchat.TurnMode(b.turn.Mode), BotID: b.bot.ID, ProjectID: b.bot.ProjectID,
			Generation: b.turn.InputSeq, PermVersion: b.turn.PermVersion, DirectoryEpoch: b.snapshot.Roots.DirectoryEpoch,
			GrantIDs: slices.Clone(b.snapshot.Roots.GrantIDs), ApprovalSeqs: slices.Clone(b.snapshot.Roots.ApprovalSeqs)}}
	for _, i := range b.inputs {
		if i.Signal {
			t.SignalIDs = append(t.SignalIDs, i.ID)
		} else {
			t.MessageIDs = append(t.MessageIDs, i.ID)
			if !i.Copy && i.Authority == string(botchat.Instruction) {
				t.Authorization.InstructionIDs = append(t.Authorization.InstructionIDs, i.ID)
			}
		}
	}
	return t
}

func (s *Supervisor) startBots(ctx context.Context) {
	if refresh := s.opt.Bot.AgentSummaries; refresh != nil && s.opt.Log.Store.BotAgentsEnabled() {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			refresh(ctx, s)
		}()
	}
	s.botWake = make(chan struct{}, 1)
	s.botTimers = map[string]*time.Timer{}
	s.unlisten = s.opt.Log.Listen(func(ev event.Event) {
		if ctx.Err() != nil || ev.Seq == 0 {
			return
		}
		switch ev.Type {
		case event.BotMessageCreated, event.BotChanged, event.BotDelegationPut, event.BotTurnRetryRequested, event.SignalReceived, event.SignalTriaged:
			s.wakeBots()
		case event.BotMessageReceipt:
			var p event.BotMessageReceiptPayload
			if ev.Decode(&p) == nil && p.Receipt.State == "delivered" && strings.HasPrefix(p.Receipt.Recipient, "bot:") {
				s.wakeBots()
			}
		}
	})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, timer := range s.botTimers {
				timer.Stop()
			}
			clear(s.botTimers)
			clear(s.gathers)
		}()
		sweep := s.opt.Bot.Sweep
		if sweep <= 0 {
			sweep = botSweep
		}
		ticker := time.NewTicker(sweep)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-s.botWake:
			}
			if !provider.Usable(ctx, s.opt.Provider) {
				continue
			}
			bots, err := s.opt.Log.Store.Bots(ctx, true)
			if err != nil {
				if ctx.Err() == nil {
					slog.Warn("supervisor: scan bots", "err", err)
				}
				continue
			}
			for _, bot := range bots {
				s.signal(bot.ID)
			}
		}
	}()
	s.wakeBots()
}

func (s *Supervisor) wakeBots() {
	select {
	case s.botWake <- struct{}{}:
	default:
	}
}

func (s *Supervisor) botWorker(botID string, ch chan struct{}) {
	defer s.wg.Done()
	for {
		select {
		case <-ch:
		default:
		}
		again, wait, err := s.nextBotTurn(s.ctx, botID)
		if err != nil && s.ctx.Err() == nil {
			slog.Warn("supervisor: bot turn", "bot", botID, "err", err)
		}
		// An operator compaction cannot mutate a segment while a crash-
		// recoverable turn still owns it.
		_, activeErr := s.opt.Log.Store.ActiveBotTurn(s.ctx, botID)
		canMaintain := errors.Is(activeErr, store.ErrNotFound)
		if canMaintain {
			s.runOps(botID)
		}
		s.mu.Lock()
		if s.ctx.Err() == nil && (again || len(ch) > 0 || canMaintain && len(s.ops[botID]) > 0) {
			s.mu.Unlock()
			continue
		}
		delete(s.queues, botID)
		s.setBotGatherLocked(botID, wait)
		s.mu.Unlock()
		return
	}
}

func (s *Supervisor) setBotGatherLocked(botID string, wait time.Duration) {
	if timer := s.botTimers[botID]; timer != nil {
		timer.Stop()
		delete(s.botTimers, botID)
	}
	if wait <= 0 || s.ctx.Err() != nil {
		delete(s.gathers, botID)
		return
	}
	s.gathers[botID] = true
	// An idle gather is not a binding barrier. Re-enter via signal so that
	// PauseIfIdle still wins against any timer callback already in flight.
	s.botTimers[botID] = time.AfterFunc(wait, func() { s.signal(botID) })
}

func (s *Supervisor) nextBotTurn(ctx context.Context, botID string) (bool, time.Duration, error) {
	if !provider.Usable(ctx, s.opt.Provider) || s.opt.Bot.BindingVersion == "" {
		return false, 0, nil
	}
	st := s.opt.Log.Store
	bot, err := st.Bot(ctx, botID)
	if err != nil {
		return false, 0, err
	}
	active, err := st.ActiveBotTurn(ctx, botID)
	if err == nil {
		b := botWork{bot: bot, turn: active.BotTurnStartedPayload}
		b.conv, err = st.Conversation(ctx, b.turn.ConversationID)
		if err != nil {
			return false, 0, err
		}
		if err = s.restoreBotWork(ctx, &b); err != nil {
			if ctx.Err() != nil {
				return false, 0, ctx.Err()
			}
			return true, 0, s.endBotTurn(ctx, b, "blocked", "snapshot_changed", "", 0)
		}
		return s.processBotWork(ctx, b)
	}
	if !errors.Is(err, store.ErrNotFound) || bot.ArchivedAt != 0 {
		if errors.Is(err, store.ErrNotFound) {
			err = nil
		}
		return false, 0, err
	}
	latest, err := st.LatestBotTurn(ctx, botID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, 0, err
	}
	b, wait, err := s.claimBotWork(ctx, bot, latest)
	if err != nil || b.turn.TurnNo == 0 {
		return false, wait, err
	}
	return s.processBotWork(ctx, b)
}

func botEvent(typ event.Type, threadID string, at int64, payload any) event.Event {
	ev := event.New(typ, event.ActorSupervisor, threadID, payload)
	ev.TS = at
	return ev
}

func (s *Supervisor) botCandidates(ctx context.Context, bot store.Bot, now int64, triage bool) ([]botCandidate, time.Time, error) {
	st := s.opt.Log.Store
	rows, next, err := s.opt.Bot.Inbox.ReadyInbox(ctx, bot.ID, 0)
	if err != nil {
		return nil, next, err
	}
	// Turn claims are never implicitly released after a failed or interrupted
	// execution. An explicit terminal turn leaves the original item pending
	// for the user, rather than treating it as a fresh instruction on restart.
	var held map[botInput]bool
	var out []botCandidate
	var hourlyReady time.Time
	var hourlyChecked bool
	for _, row := range rows {
		m, err := st.ResolveMessage(ctx, row.ConversationID, row.MessageID)
		if err != nil {
			return nil, next, err
		}
		c, err := st.Conversation(ctx, row.ConversationID)
		if err != nil {
			return nil, next, err
		}
		if c.BotID != bot.ID || (c.Kind != "main" && c.Kind != "topic") || m.Legacy {
			continue
		}
		var flags botchat.MessageFlags
		if m.From == "system" && m.Origin == "system" && m.Content == botchat.CollaborationWake && len(m.Flags) > 0 {
			if err := json.Unmarshal(m.Flags, &flags); err != nil {
				return nil, next, err
			}
		}
		if flags.CollaborationWake != "" {
			if !hourlyChecked {
				hourlyReady, err = st.CollaborationBudgetReady(ctx, bot.ID, time.UnixMilli(now), s.opt.Bot.CollaborationHourlyLimit)
				if err != nil {
					return nil, next, err
				}
				hourlyChecked = true
			}
			if !hourlyReady.IsZero() {
				if next.IsZero() || next.After(hourlyReady) {
					next = hourlyReady
				}
				continue
			}
			q, err := st.CollaborationQueueFor(ctx, bot.ID, flags.CollaborationWake, time.UnixMilli(now))
			if err != nil {
				return nil, next, err
			}
			if q.Total == 0 {
				continue
			}
		}
		input := botInput{ID: m.ID, Seq: row.MessageSeq, Authority: row.Receipt.Authority}
		human := row.Receipt.Authority == "instruction" && m.Origin == "user" && m.From == "user"
		control := row.Receipt.Authority == "instruction" && (m.BotKind == "steer" || m.BotKind == "stop")
		// D owns info deadlines. An urgent/elapsed batch can include items
		// whose individual ReadyAt is still in the future.
		out = append(out, botCandidate{botInput: input, conv: c.ID, ready: min(now, row.ReadyAt), human: human,
			urgent: m.Urgent || control, control: control, collaboration: flags.CollaborationWake})
	}
	if triage {
		signals, err := st.Signals(ctx, store.SignalFilter{ProjectID: bot.ProjectID, Status: event.SignalPending, Limit: 200})
		if err != nil {
			return nil, next, err
		}
		if len(signals) != 0 {
			main, err := st.BotMainConversation(ctx, bot.ID)
			if err != nil {
				return nil, next, err
			}
			for _, sig := range signals {
				out = append(out, botCandidate{botInput: botInput{ID: sig.ID, Seq: sig.ReceivedSeq, Signal: true, Version: sig.UpdatedAt},
					conv: main.ID, ready: sig.UpdatedAt, urgent: sig.Urgent, gather: true})
			}
		}
	}
	if len(out) != 0 {
		_, _, err = st.Write(ctx, func(w *store.Writer) error {
			held, err = heldBotInputs(ctx, w, bot.ID)
			if err != nil {
				return err
			}
			for i := range out {
				c := &out[i]
				if c.human && held[c.botInput] {
					c.retryOf, err = w.PendingBotModelRetry(c.conv, c.ID)
					if err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, next, err
		}
	}
	out = slices.DeleteFunc(out, func(c botCandidate) bool { return held[c.botInput] && c.retryOf == 0 })
	slices.SortStableFunc(out, func(a, b botCandidate) int {
		if a.control != b.control {
			if a.control {
				return -1
			}
			return 1
		}
		if a.urgent != b.urgent {
			if a.urgent {
				return -1
			}
			return 1
		}
		if a.ready != b.ready {
			if a.ready < b.ready {
				return -1
			}
			return 1
		}
		if a.Seq < b.Seq {
			return -1
		}
		if a.Seq > b.Seq {
			return 1
		}
		return 0
	})
	return out, next, nil
}

func heldBotInputs(ctx context.Context, w *store.Writer, botID string) (map[botInput]bool, error) {
	rows, err := w.Tx().QueryContext(ctx, `SELECT j.value FROM bot_turns t, json_each(t.inputs) j
		WHERE t.bot_id=? AND (t.state IN ('blocked','stopped') OR t.mode='triage' AND t.state='done')`, botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := map[botInput]bool{}
	for rows.Next() {
		var raw string
		var i botInput
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &i); err != nil {
			return nil, err
		}
		held[i] = true
	}
	return held, rows.Err()
}

func (s *Supervisor) claimBotWork(ctx context.Context, bot store.Bot, latest store.BotTurn) (botWork, time.Duration, error) {
	var b botWork
	now := s.opt.Now().UnixMilli()
	perms, err := s.botPermissions(ctx, bot)
	if err != nil {
		return b, 0, err
	}
	if !botchat.CanRead(perms, botchat.ReadTarget{Kind: botchat.ReadConversation, BotID: bot.ID, ProjectID: bot.ProjectID, Visible: true}) {
		return b, 0, nil
	}
	candidates, next, err := s.botCandidates(ctx, bot, now, perms.AllowsTool(botchat.ModeTriage, "signal_triage") && s.opt.Bot.Tools != nil)
	if err != nil {
		return b, 0, err
	}
	var wait time.Duration
	if !next.IsZero() {
		wait = max(time.Millisecond, next.Sub(time.UnixMilli(now)))
	}
	if len(candidates) > 0 {
		resume, err := s.opt.Log.Store.CollaborationBudgetReady(ctx, bot.ID, time.UnixMilli(now), s.opt.Bot.CollaborationHourlyLimit)
		if err != nil {
			return b, 0, err
		}
		if !resume.IsZero() {
			candidates = slices.DeleteFunc(candidates, func(c botCandidate) bool { return !c.human })
			d := max(time.Millisecond, resume.Sub(time.UnixMilli(now)))
			if wait == 0 || wait > d {
				wait = d
			}
		}
	}

	if latest.AutoStreak >= MaxAutoTurns {
		candidates = slices.DeleteFunc(candidates, func(c botCandidate) bool { return !c.human && c.collaboration == "" })
	}
	if len(candidates) == 0 {
		return b, wait, nil
	}
	// Choose a ready conversation, not just the first row: an immediate
	// message in another conversation can run while a batch gathers.
	gather := s.opt.Bot.Gather
	if gather == 0 {
		gather = botGather
	}
	type batchKey struct {
		conv   string
		triage bool
	}
	deadlines := map[batchKey]int64{}
	for _, c := range candidates {
		key := batchKey{c.conv, c.Signal}
		deadline := c.ready
		if c.gather && !c.urgent {
			deadline += max(0, gather.Milliseconds())
		}
		if due, ok := deadlines[key]; !ok || deadline < due {
			deadlines[key] = deadline
		}
	}
	var pick botCandidate
	for _, c := range candidates {
		if delay := deadlines[batchKey{c.conv, c.Signal}] - now; delay <= 0 {
			pick = c
			break
		} else if d := time.Duration(delay) * time.Millisecond; wait == 0 || d < wait {
			wait = d
		}
	}
	if pick.ID == "" {
		return b, wait, nil
	}
	st := s.opt.Log.Store
	conv, err := st.Conversation(ctx, pick.conv)
	if err != nil {
		return b, 0, err
	}
	b.bot, b.conv = bot, conv
	b.turn = event.BotTurnStartedPayload{BotID: bot.ID, ConversationID: conv.ID, Mode: string(botchat.ModeChat),
		BindingVersion: s.opt.Bot.BindingVersion, PermVersion: bot.PermVersion, IsAuto: true}
	if pick.Signal {
		b.turn.Mode = string(botchat.ModeTriage)
	}
	b.snapshot.RetryOf = pick.retryOf
	b.snapshot.Collaboration = pick.collaboration
	for _, c := range candidates {
		if c.conv != pick.conv || c.Signal != pick.Signal || c.collaboration != pick.collaboration || len(b.inputs) >= botBatch ||
			(pick.retryOf != 0 && c.ID != pick.ID) || c.retryOf != pick.retryOf {
			continue
		}
		b.inputs = append(b.inputs, c.botInput)
		b.turn.InputSeq = max(b.turn.InputSeq, c.Seq)
		b.turn.IsAuto = b.turn.IsAuto && !c.human
	}
	if b.turn.IsAuto {
		b.turn.AutoStreak = latest.AutoStreak + 1
	}
	slices.SortFunc(b.inputs, func(a, z botInput) int {
		if a.Seq < z.Seq {
			return -1
		}
		if a.Seq > z.Seq {
			return 1
		}
		return 0
	})
	b.snapshot.ProfileVersion, b.snapshot.DraftID = bot.ProfileVersion, newID()
	b.snapshot.PermissionsHash = botPermissionsHash(perms)
	if b.snapshot.Through, err = st.LastSeq(ctx); err != nil {
		return botWork{}, 0, err
	}
	if err := s.loadBotInputs(ctx, &b); err != nil {
		return botWork{}, 0, err
	}
	if s.opt.Bot.Roots != nil {
		if b.snapshot.Roots, err = s.opt.Bot.Roots(ctx, b.context()); err != nil {
			return botWork{}, 0, err
		}
	}
	var collaborationInbox store.CollaborationInbox
	if pick.collaboration != "" {
		collaborationInbox, err = st.CollaborationQueueFor(ctx, bot.ID, pick.collaboration, time.UnixMilli(now))
		if err != nil {
			return botWork{}, 0, err
		}
	}
	b.snapshot.Tail, err = s.botTail(ctx, b, perms, candidates)
	if err != nil {
		return botWork{}, 0, err
	}
	if pick.collaboration != "" {
		item := botchat.MakeCollaborationInboxItem(collaborationInbox, pick.ID, conv.ID, pick.collaboration, pick.Seq, pick.urgent)
		b.snapshot.CollaborationInboxItem = &item
		b.snapshot.Tail = botchat.RenderData(item.Intent, item.Body) + "\n" + b.snapshot.Tail
	}
	if err := s.prepareBotRequest(ctx, &b, perms, false); err != nil {
		return botWork{}, 0, err
	}
	b.turn.Inputs, _ = json.Marshal(b.inputs)
	b.turn.Snapshot, _ = json.Marshal(b.snapshot)
	_, err = s.opt.Log.Write(ctx, func(w *store.Writer) error {
		if err := s.checkBotStart(ctx, w, b, latest); err != nil {
			return err
		}
		if b.turn.TurnNo, err = w.NextBotTurnNo(conv.ID); err != nil {
			return err
		}
		if pick.collaboration != "" {
			claimed, err := w.ClaimCollaborationTurn(pick.collaboration, bot.ID, store.CollaborationTurnKey(conv.ID, b.turn.TurnNo), time.UnixMilli(now), s.opt.Bot.CollaborationHourlyLimit)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(claimed, collaborationInbox) {
				return errBotDrift
			}
		}
		_, err := w.Append(botEvent(event.BotTurnStarted, conv.ThreadID, max(now, latest.CreatedAt+1), b.turn))
		return err
	})
	if pick.collaboration != "" && (errors.Is(err, store.ErrCollaborationBudget) || errors.Is(err, store.ErrCollaborationClosed) || errors.Is(err, store.ErrNotFound) || errors.Is(err, errBotDrift)) {
		return botWork{}, s.opt.Bot.Sweep, nil
	}
	return b, 0, err
}

func (s *Supervisor) loadBotInputs(ctx context.Context, b *botWork) error {
	st := s.opt.Log.Store
	for _, i := range b.inputs {
		if i.Signal {
			continue
		}
		m, err := st.ResolveMessage(ctx, b.conv.ID, i.ID)
		if err != nil {
			return err
		}
		if m.Legacy || m.Seq != i.Seq {
			return store.ErrBotConflict
		}
		b.messages = append(b.messages, m)
		if b.snapshot.RequestHash != "" || i.Copy || i.Authority != "instruction" {
			continue // recovery keeps the original revisions
		}
		var id string
		var revision int64
		switch m.BotKind {
		case "delegate":
			id = m.DelegationID
			if id != "" {
				d, err := st.BotDelegation(ctx, id)
				if err != nil {
					return err
				}
				revision = d.Revision
			}
		case "steer":
			var link struct {
				Control *struct {
					DelegationID string `json:"delegation_id"`
					Revision     int64  `json:"revision"`
				} `json:"control"`
			}
			if err := json.Unmarshal(m.Flags, &link); err == nil && link.Control != nil {
				id, revision = link.Control.DelegationID, link.Control.Revision
			}
		}
		if id != "" {
			if b.snapshot.Delegations == nil {
				b.snapshot.Delegations = map[string]int64{}
			}
			b.snapshot.Delegations[id] = revision
		}
	}
	return nil
}

func (s *Supervisor) restoreBotWork(ctx context.Context, b *botWork) error {
	if b.bot.ArchivedAt != 0 || b.conv.ArchivedAt != 0 || b.turn.BindingVersion != s.opt.Bot.BindingVersion || b.turn.PermVersion != b.bot.PermVersion ||
		json.Unmarshal(b.turn.Inputs, &b.inputs) != nil || json.Unmarshal(b.turn.Snapshot, &b.snapshot) != nil || len(b.inputs) == 0 ||
		b.snapshot.ProfileVersion != b.bot.ProfileVersion || b.snapshot.RequestHash == "" || b.snapshot.DraftID == "" {
		return store.ErrBotConflict
	}
	if err := s.loadBotInputs(ctx, b); err != nil {
		return err
	}
	p, err := s.botPermissions(ctx, b.bot)
	if err != nil {
		return err
	}
	if botPermissionsHash(p) != b.snapshot.PermissionsHash {
		return errBotStale
	}
	return s.prepareBotRequest(ctx, b, p, true)
}

func (s *Supervisor) checkBotStart(ctx context.Context, w *store.Writer, b botWork, latest store.BotTurn) error {
	if _, err := w.ActiveBotTurn(b.bot.ID); !errors.Is(err, store.ErrNotFound) {
		if err == nil {
			return store.ErrBotConflict
		}
		return err
	}
	t := w.Tx()
	// D only consumes after a persisted turn. A newer turn can have completed
	// this ready batch between the scan and obtaining this writer.
	var newer bool
	if err := t.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_turns WHERE bot_id=? AND (?=0 OR created_at>?))`,
		b.bot.ID, latest.TurnNo, latest.CreatedAt).Scan(&newer); err != nil {
		return err
	}
	if newer {
		return store.ErrBotConflict
	}
	if b.snapshot.RetryOf != 0 {
		from, err := w.PendingBotModelRetry(b.conv.ID, b.inputs[0].ID)
		if err != nil {
			return err
		}
		if from != b.snapshot.RetryOf {
			return store.ErrBotConflict
		}
	}
	for _, i := range b.inputs {
		if !i.Signal {
			continue
		} // chat eligibility belongs to D's ReadyInbox
		var ok bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM signals WHERE id=? AND project_id=? AND received_seq=? AND updated_at=? AND status='pending')`,
			i.ID, b.bot.ProjectID, i.Seq, i.Version).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return store.ErrBotConflict
		}
	}
	return s.liveBotTurn(ctx, w, b)
}

var (
	errBotStale     = errors.New("bot turn state or permission changed")
	errBotDrift     = errors.New("bot tool call changed during replay")
	errBotUncertain = errors.New("bot tool outcome is uncertain")
	errBotLimit     = errors.New("bot tool call limit exhausted")
	errBotBudget    = errors.New("bot model call budget exhausted")
	errBotArguments = errors.New("bot repeatedly sent invalid tool arguments")
	// errBotSilent ends a turn that chose stay_silent; it is not a failure.
	errBotSilent = errors.New("bot turn stayed silent")
)

// liveBotTurn and the effect check run under the same writer lock as control
// events. A control committed before this effect prevents it; a control
// committed later does not undo the already committed effect.
func (s *Supervisor) liveBotTurn(ctx context.Context, w *store.Writer, b botWork) error {
	live, err := w.Bot(b.bot.ID)
	if err != nil {
		return err
	}
	conv, err := w.Conversation(b.conv.ID)
	if err != nil {
		return err
	}
	if live.ArchivedAt != 0 || conv.ArchivedAt != 0 || live.PermVersion != b.turn.PermVersion || live.ProfileVersion != b.snapshot.ProfileVersion {
		return errBotStale
	}
	if b.turn.TurnNo != 0 {
		t, err := w.ActiveBotTurn(b.bot.ID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (t.ConversationID != b.conv.ID || t.TurnNo != b.turn.TurnNo)) {
			return errBotStale
		}
		if err != nil {
			return err
		}
	}
	if s.opt.Bot.Permissions != nil {
		p, err := s.botPermissions(ctx, live)
		if err != nil {
			return err
		}
		if botPermissionsHash(p) != b.snapshot.PermissionsHash {
			return errBotStale
		}
	}
	for _, id := range b.memoryIDs {
		if _, err := w.ScopedMemory(botScope(b.bot), id); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errBotStale
			}
			return err
		}
	}
	if b.turn.TurnNo == 0 {
		return nil // persist a stale delegation claim so it can be blocked, not retried as new
	}
	for id, revision := range b.snapshot.Delegations {
		d, err := w.BotDelegation(id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (d.Revision != revision || d.State != "active" || d.ExpiresAt <= s.opt.Now().UnixMilli())) {
			return errBotStale
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Supervisor) processBotWork(ctx context.Context, b botWork) (bool, time.Duration, error) {
	mainID := b.conv.ThreadID
	if b.conv.Kind != "main" {
		main, err := s.opt.Log.Store.BotMainConversation(ctx, b.bot.ID)
		if err != nil {
			return false, 0, err
		}
		mainID = main.ThreadID
	}
	ctx = tool.WithTurn(ctx, tool.Turn{ThreadID: b.conv.ThreadID, MainThreadID: mainID, ProjectID: b.bot.ProjectID,
		TopicID: b.conv.SubjectID, FirstSeq: b.inputs[0].Seq, ReplyTo: b.turn.InputSeq})
	ctx = sysmap.WithRefs(ctx, sysmap.Refs{ThreadID: b.conv.ThreadID})
	s.mu.Lock()
	s.active[b.bot.ID] = &activity{ThreadID: b.conv.ThreadID, Topic: b.conv.SubjectID, Since: time.Now()}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.active, b.bot.ID); s.mu.Unlock() }()
	modelCtx, cancelModel := context.WithCancel(ctx)
	defer cancelModel()
	unlisten := s.opt.Log.Listen(func(ev event.Event) {
		if ev.Type != event.BotTurnFinished {
			return
		}
		var p event.BotTurnStatePayload
		if ev.Decode(&p) == nil && p.BotID == b.bot.ID && p.ConversationID == b.conv.ID && p.TurnNo == b.turn.TurnNo {
			cancelModel()
		}
	})
	defer unlisten()
	active, activeErr := s.opt.Log.Store.ActiveBotTurn(ctx, b.bot.ID)
	if errors.Is(activeErr, store.ErrNotFound) || activeErr == nil && (active.ConversationID != b.conv.ID || active.TurnNo != b.turn.TurnNo) {
		return true, 0, nil
	}
	if activeErr != nil {
		return false, 0, activeErr
	}
	text, ordinal, err := s.runBotModel(modelCtx, b)
	if modelCtx.Err() != nil && ctx.Err() == nil {
		return true, 0, nil
	}
	if ctx.Err() != nil {
		return false, 0, ctx.Err() // resume the same turn after shutdown
	}
	silent := errors.Is(err, errBotSilent)
	if silent {
		err = nil
	}
	state, reason := botEndState(err)
	var modelErr *botModelError
	if errors.As(err, &modelErr) {
		// Provider messages can contain upstream response bodies. Record only
		// structural diagnostics; never put them in the conversation or logs.
		b.cause, b.httpStatus = provider.FailureCause(modelErr.cause)
		slog.Warn("supervisor: bot model response failed", "bot", b.bot.ID, "turn", b.turn.TurnNo,
			"model_calls", modelErr.attempts, "http_status", b.httpStatus, "cause", b.cause, "transient", provider.Transient(modelErr.cause))
	}
	if !silent && state == "done" && strings.TrimSpace(text) == "" && b.hasUserInput() {
		// Tool-only turns (steer, delegate) still acknowledge each human input.
		text = botReceiptText
	}
	if err = s.endBotTurn(ctx, b, state, reason, text, ordinal); err != nil {
		state, reason = botEndState(err)
		if reason != "execution_failed" && reason != "" {
			err = s.endBotTurn(ctx, b, state, reason, "", 0)
		}
		return err == nil, 0, err
	}
	if state == "done" && b.turn.Mode == string(botchat.ModeChat) {
		s.maybeCompactBot(ctx, b)
	}
	return true, 0, nil
}

type botModelError struct {
	cause    error
	attempts int
}

func (*botModelError) Error() string { return "bot model response failed" }

func botEndState(err error) (state, reason string) {
	var modelErr *botModelError
	switch {
	case err == nil:
		return "done", ""
	case errors.Is(err, errBotStale):
		return "blocked", "authority_changed"
	case errors.Is(err, errBotDrift):
		return "blocked", "step_changed"
	case errors.Is(err, errBotUncertain):
		return "blocked", "uncertain_effect"
	case errors.Is(err, errBotLimit):
		return "blocked", "tool_call_limit"
	case errors.Is(err, errBotBudget):
		return "blocked", "model_limit"
	case errors.Is(err, errBotArguments):
		return "blocked", "tool_arguments"
	case errors.As(err, &modelErr):
		return "blocked", "model_failed"
	default:
		return "blocked", "execution_failed"
	}
}

func (s *Supervisor) runBotModel(ctx context.Context, b botWork) (string, int, error) {
	var n int
	st := s.opt.Log.Store
	for ; n < MaxSteps; n++ {
		_, err := st.BotTurnStep(ctx, b.conv.ID, b.turn.TurnNo, store.BotModelOrdinal+n)
		if errors.Is(err, store.ErrNotFound) {
			break
		}
		if err != nil {
			return "", 0, err
		}
	}
	req := b.req
	ordinal, retry, reported := 0, 0, 0
	seen := map[string]int{}
	argumentStreaks := map[string]int{}
	asked := false
	var overflow bool
	for ; n < MaxSteps; n++ {
		if err := s.meterBotCall(ctx, b, n); err != nil {
			return "", ordinal, err
		}
		s.mu.Lock()
		s.active[b.bot.ID].Step = n
		s.mu.Unlock()
		streamed := false
		modelReq := req.WithToolArgumentErrors()
		if b.bot.Kind == string(botchat.RoleLead) {
			modelReq = modelReq.WithNonStrictResponsesTool("delegate")
		}
		resp, err := s.opt.Provider.Stream(ctx, modelReq, func(d provider.Delta) {
			streamed = streamed || d.Text != "" || d.Thinking != ""
		})
		if err != nil {
			if !streamed && !overflow && ordinal == 0 && isOverflow(err) {
				overflow = true
				req = trimBotRequest(b.req, int(SoftRatio*float64(s.window(ctx))), b.head, b.protected)
				continue
			}
			if !streamed && provider.Transient(err) && retry < 2 && n < MaxSteps-1 {
				if err := s.waitBotRetry(ctx, retry); err != nil {
					return "", ordinal, err
				}
				retry++
				continue
			}
			return "", ordinal, &botModelError{cause: err, attempts: n + 1}
		}
		retry = 0
		s.record(b.conv.ThreadID, b.bot.Kind, provider.ModelOf(resp, s.opt.Model), s.opt.Provider, resp)
		calls, text := resp.Message.ToolCalls(), resp.Message.PlainText()
		if len(calls) == 0 {
			// A stream can emit prose before asking for tools; only after
			// completion do we know this is the final, user-facing answer.
			text = boundBotReply(text)
			if b.snapshot.Collaboration == "" && strings.TrimSpace(text) != "" && ctx.Err() == nil {
				s.opt.Log.Emit(botEvent(event.BotMessageDelta, b.conv.ThreadID, s.opt.Now().UnixMilli(), event.BotMessageDeltaPayload{
					BotID: b.bot.ID, ConversationID: b.conv.ID, TurnNo: b.turn.TurnNo, MessageID: b.snapshot.DraftID, Text: text}))
			}
			return text, ordinal, nil
		}
		if n == MaxSteps-1 || len(calls) > 128 {
			break
		}
		results := provider.Message{Role: provider.RoleTool}
		rejected := map[string]bool{}
		for _, call := range calls {
			s.mu.Lock()
			s.active[b.bot.ID].Tool = call.Name
			s.mu.Unlock()
			hash := botArgsHash(call.Args)
			key := call.Name + "\x00" + hash
			seen[key]++
			silent := call.Name == silentSpec.Name && len(calls) == 1 && strings.TrimSpace(text) == ""
			result, err := s.runBotTool(ctx, b, ordinal, call, hash, reported, silent, asked, seen[key])
			if err != nil {
				return "", ordinal, err
			}
			ordinal++
			previous, seenThisRound := rejected[call.Name]
			rejected[call.Name] = (previous || !seenThisRound) && result.ArgumentRejection != nil
			asked = asked || call.Name == "ask" && !result.IsError
			reported += result.NewMessages
			if silent && !result.IsError {
				return "", ordinal, errBotSilent
			}
			origin := "tool"
			role, mode := botchat.Role(b.bot.Kind), botchat.TurnMode(b.turn.Mode)
			if botchat.ToolAllowed(role, mode, call.Name) || s.agentToolName(role, mode, call.Name) &&
				slices.ContainsFunc(b.req.Tools, func(t provider.ToolSpec) bool { return t.Name == call.Name }) {
				origin += ":" + call.Name
			}
			r := &provider.ToolResult{CallID: call.ID, IsError: result.IsError, Content: botchat.RenderData(origin, result.Content)}
			if result.NewMessages > 0 {
				r.Content += fmt.Sprintf("\n\n【sous】收件箱有 %d 条新消息。", result.NewMessages)
			}
			results.Parts = append(results.Parts, provider.Part{ToolResult: r})
		}
		s.mu.Lock()
		s.active[b.bot.ID].Tool = ""
		s.mu.Unlock()
		// One strike per tool per completed model round, not per call in a
		// batch. A missing tool or a different result breaks its streak.
		for name := range argumentStreaks {
			if !rejected[name] {
				delete(argumentStreaks, name)
			}
		}
		for name, invalid := range rejected {
			if invalid {
				argumentStreaks[name]++
				if argumentStreaks[name] >= 3 {
					return "", ordinal, errBotArguments
				}
			}
		}
		if n == MaxSteps-2 {
			results.Parts[len(results.Parts)-1].ToolResult.Content += wrapUpNote
		}
		msg := resp.Message
		msg.Role = provider.RoleAssistant
		msg.Parts = slices.Clone(msg.Parts)
		for i, p := range msg.Parts {
			if p.Text != "" {
				msg.Parts[i].Text = botchat.RenderData("assistant", p.Text)
			}
		}
		req.Messages = append(req.Messages, msg, results)
		req.CacheAt = slices.Clone(req.CacheAt)
		if len(req.CacheAt) > 0 {
			req.CacheAt[len(req.CacheAt)-1] = len(req.Messages) - 1
		}
	}
	return "", ordinal, errBotBudget
}

func (s *Supervisor) waitBotRetry(ctx context.Context, retry int) error {
	delay := s.opt.Bot.RetryDelay
	if delay == 0 {
		delay = 2 * time.Second
	}
	t := time.NewTimer(delay << retry)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (s *Supervisor) meterBotCall(ctx context.Context, b botWork, n int) error {
	_, err := s.opt.Log.Write(ctx, func(w *store.Writer) error {
		if err := s.liveBotTurn(ctx, w, b); err != nil {
			return err
		}
		_, err := w.Append(botEvent(event.BotTurnStep, b.conv.ThreadID, s.opt.Now().UnixMilli(), event.BotTurnStepPayload{
			ConversationID: b.conv.ID, TurnNo: b.turn.TurnNo, Ordinal: store.BotModelOrdinal + n, Tool: "@model", ArgsHash: b.snapshot.RequestHash, State: "committed"}))
		return err
	})
	return err
}

func botHash(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func botArgsHash(raw json.RawMessage) string {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v, extra any
	if d.Decode(&v) == nil && errors.Is(d.Decode(&extra), io.EOF) {
		if p, err := json.Marshal(v); err == nil {
			return botHash(p)
		}
	}
	return botHash(raw)
}

type botResult struct {
	Content           string                `json:"content"`
	IsError           bool                  `json:"error,omitempty"`
	NewMessages       int                   `json:"new_messages,omitempty"`
	ArgumentRejection *botArgumentRejection `json:"argument_rejection,omitempty"`
}

// Persist only the safe field pointer, rule and expectation, beside the
// step's existing argument hash. Never retain arguments or validator text.
type botArgumentRejection struct {
	Version int    `json:"version"`
	Source  string `json:"source"`
	Bytes   int    `json:"bytes"`
	provider.ArgumentIssue
}

func botParserArgumentIssue(err error) provider.ArgumentIssue {
	var issue *botchat.ArgumentError
	if errors.As(err, &issue) {
		return provider.ArgumentIssue{Pointer: issue.Pointer, Rule: issue.Rule, Expectation: issue.Expectation}
	}
	return provider.ArgumentIssue{Rule: "parser", Expectation: "Match the declared argument schema and tool constraints."}
}

func (s *Supervisor) runBotTool(ctx context.Context, b botWork, ordinal int, call provider.ToolCall, hash string, reported int, silent, asked bool, count int) (botResult, error) {
	if ordinal >= 50 {
		return botResult{}, errBotLimit
	}
	var result botResult
	// D's count uses its own read connection, so sample before taking the
	// writer. A running turn never consumes arrivals after its snapshot.
	pending, err := s.opt.Bot.Inbox.PendingForBot(ctx, b.bot.ID, b.snapshot.Through)
	if err != nil {
		return result, err
	}
	var terminal error
	_, err = s.opt.Log.Write(ctx, func(w *store.Writer) error {
		if err := s.liveBotTurn(ctx, w, b); err != nil {
			return err
		}
		p := event.BotTurnStepPayload{ConversationID: b.conv.ID, TurnNo: b.turn.TurnNo, Ordinal: ordinal, Tool: call.Name, ArgsHash: hash}
		if p.Tool == "" {
			p.Tool = "@invalid"
		}
		old, err := w.BotTurnStep(b.conv.ID, b.turn.TurnNo, ordinal)
		replay := err == nil
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if replay && (old.Tool != p.Tool || old.ArgsHash != p.ArgsHash) {
			return errBotDrift
		}
		if replay && old.State == "uncertain" {
			return errBotUncertain
		}
		var refusal string
		var rejection *botArgumentRejection
		argumentRefusal := func(source string, issue provider.ArgumentIssue) {
			rejection = &botArgumentRejection{Version: 1, Source: source, Bytes: len(call.Args), ArgumentIssue: issue}
			refusal = "invalid_arguments"
			if issue.Pointer != "" {
				refusal += " at " + issue.Pointer
			}
			refusal += ": " + issue.Expectation
		}
		role, mode := botchat.Role(b.bot.Kind), botchat.TurnMode(b.turn.Mode)
		adapter := s.opt.Bot.Tools
		p2 := botchat.ToolAllowed(role, mode, call.Name)
		p3 := s.agentToolName(role, mode, call.Name)
		if p3 {
			adapter = s.opt.Bot.AgentTools
		}
		if (!p2 && !p3) || !slices.ContainsFunc(b.req.Tools, func(t provider.ToolSpec) bool { return t.Name == call.Name }) {
			refusal = "tool_not_allowed"
		} else if issue, invalid := call.ArgumentIssue(); invalid {
			argumentRefusal("responses_schema", issue)
		} else if call.Name == "stay_silent" && !silent || call.Name == "ask" && asked {
			refusal = "tool_limit"
		} else if call.Name == "current_time" {
			if err := botchat.ValidateRetainedArgs(botTimeSpec().Schema, call.Args); err != nil {
				argumentRefusal("bot_parser", botParserArgumentIssue(err))
			}
		} else if !p3 && slices.ContainsFunc(botchat.ToolSpecs(role, mode), func(t botchat.ToolSpec) bool { return t.Name == call.Name }) {
			if _, err := botchat.ParseTool(role, mode, call.Name, call.Args, s.opt.Now()); errors.Is(err, botchat.ErrInvalid) {
				argumentRefusal("bot_parser", botParserArgumentIssue(err))
			} else if err != nil {
				refusal = botchat.ToolRefusalResult(err)
			}
		}
		if refusal == "" && count > maxSameCall {
			refusal = "tool_limit"
		}
		tc := b.context()
		stepKey := BotStepKey{b.conv.ID, b.turn.TurnNo, ordinal}
		if refusal == "" && call.Name != "stay_silent" && call.Name != "current_time" {
			var denied error
			switch checker, ok := adapter.(BotReplayChecker); {
			case adapter == nil:
				denied = botchat.ErrDenied
			case ok && replay && old.State == "committed":
				denied = checker.CheckReplay(ctx, w, tc, stepKey, call)
			default:
				denied = adapter.Check(ctx, w, tc, call)
			}
			if store.IsDatabaseError(denied) || errors.Is(denied, context.Canceled) || errors.Is(denied, context.DeadlineExceeded) {
				return denied
			}
			if denied != nil {
				refusal = botchat.ToolRefusalResult(denied)
			}
		}
		at := s.opt.Now().UnixMilli()
		switch {
		case replay && old.State == "intended":
			p.State = "uncertain"
			if reconciler, ok := adapter.(BotEffectReconciler); ok && refusal == "" {
				out, found, err := reconciler.Reconcile(ctx, w, tc, stepKey, call, old.EffectRef)
				if err != nil {
					return err
				}
				if found {
					p.State, p.EffectRef = "committed", out.EffectRef
					result.Content, result.IsError = out.Content, out.IsError
				}
			}
			if p.State == "uncertain" {
				terminal = errBotUncertain
				_, err := w.Append(botEvent(event.BotTurnStep, b.conv.ThreadID, at, p))
				return err
			}
		case replay:
			if old.State == "committed" && refusal != "" {
				return errBotStale
			}
			return json.Unmarshal([]byte(old.Result), &result)
		case refusal != "":
			p.State, result.Content, result.IsError = "rejected", refusal, true
			result.ArgumentRejection = rejection
		default:
			p.State = "intended"
			if _, err := w.Append(botEvent(event.BotTurnStep, b.conv.ThreadID, at, p)); err != nil {
				return err
			}
			p.State = "committed"
			switch call.Name {
			case "stay_silent":
			case "current_time":
				result.Content = s.opt.Now().Format(time.RFC3339)
			default:
				out, err := adapter.Execute(ctx, w, tc, stepKey, call)
				if err != nil {
					return err
				}
				result.Content, result.IsError, p.EffectRef = out.Content, out.IsError, out.EffectRef
			}
		}
		result.NewMessages = max(0, pending-reported)
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		p.Result = string(raw)
		_, err = w.Append(botEvent(event.BotTurnStep, b.conv.ThreadID, at, p))
		return err
	})
	if err == nil {
		err = terminal
	}
	return result, err
}

func (s *Supervisor) endBotTurn(ctx context.Context, b botWork, state, reason, text string, ordinal int) error {
	at := s.opt.Now().UnixMilli()
	_, err := s.opt.Log.Write(ctx, func(w *store.Writer) error {
		current, err := w.ActiveBotTurn(b.bot.ID)
		if errors.Is(err, store.ErrNotFound) || err == nil && (current.ConversationID != b.conv.ID || current.TurnNo != b.turn.TurnNo) {
			return nil // a control transaction already stopped this generation
		}
		if err != nil {
			return err
		}
		if state == "done" {
			if err := s.liveBotTurn(ctx, w, b); err != nil {
				return err
			}
			if _, err := w.BotTurnStep(b.conv.ID, b.turn.TurnNo, ordinal); !errors.Is(err, store.ErrNotFound) {
				if err == nil {
					return errBotDrift
				}
				return err
			}
			if b.snapshot.Collaboration == "" && strings.TrimSpace(text) != "" {
				if err := s.appendBotTurnReplies(ctx, w, b, boundBotReply(text), at); err != nil {
					return err
				}
			}
		}
		finished := event.BotTurnStatePayload{
			BotID: b.bot.ID, ConversationID: b.conv.ID, TurnNo: b.turn.TurnNo, State: state, ReasonCode: reason}
		if reason == "model_failed" {
			finished.Cause, finished.HTTPStatus = b.cause, b.httpStatus
		}
		if _, err := w.Append(botEvent(event.BotTurnFinished, b.conv.ThreadID, at, finished)); err != nil {
			return err
		}
		if state == "done" {
			var consumed []string
			for _, i := range b.inputs {
				if !i.Signal && !i.Copy {
					consumed = append(consumed, i.ID)
				}
			}
			if len(consumed) != 0 {
				return s.opt.Bot.Inbox.CompleteInbox(ctx, w, b.bot.ID, b.conv.ID, b.turn.TurnNo, consumed)
			}
		}
		return nil
	})
	return err
}

func boundBotReply(text string) string {
	if runes := []rune(text); len(runes) > 20000 {
		return string(runes[:19999]) + "…"
	}
	return text
}

func (s *Supervisor) appendBotTurnReplies(ctx context.Context, w *store.Writer, b botWork, text string, at int64) error {
	var inputs []store.ConversationMessage
	moved := false
	for _, m := range b.messages {
		i := slices.IndexFunc(b.inputs, func(i botInput) bool { return i.ID == m.ID })
		if i < 0 || b.inputs[i].Copy || !(m.Origin == "user" || m.Origin == "bot" && m.BotKind == "ask") {
			continue
		}
		// A moved message is answered by the lead; the supervisor's turn text
		// must not mark it replied or restate it in the user's conversation.
		handedOff, err := w.BotTurnHandedOff(b.conv.ID, b.turn.TurnNo, m.ID)
		if err != nil {
			return err
		}
		if handedOff {
			moved = true
			continue
		}
		inputs = append(inputs, m)
	}
	if moved && len(inputs) == 0 {
		return nil // the handoff row and the lead's reply already show the outcome
	}
	appendReply := s.appendBotReply
	if s.opt.Bot.Replies != nil {
		appendReply = s.opt.Bot.Replies.AppendBotTurnReply
	}
	reply := BotReply{Turn: b.context(), MessageID: b.snapshot.DraftID, Text: text, To: "user", At: at}
	if len(inputs) == 0 {
		return appendReply(ctx, w, reply)
	}
	for i, m := range inputs {
		last := i == len(inputs)-1
		if !last && m.Origin != "user" {
			continue
		}
		replied, err := w.BotTurnRepliedTo(b.conv.ID, b.turn.TurnNo, m.ID)
		if err != nil {
			return err
		}
		if replied {
			continue
		}
		r := reply
		r.To, r.ReplyToID, r.ReplyToSeq = m.From, m.ID, m.Seq
		if !last {
			// Earlier inputs get a receipt, not a copy of the answer.
			r.MessageID, r.Text = newID(), botReceiptText
		}
		if err := appendReply(ctx, w, r); err != nil {
			return err
		}
	}
	return nil
}

const botReceiptText = "已收到这条消息。"

// hasUserInput reports whether the turn consumes a message the user wrote.
func (b botWork) hasUserInput() bool {
	for _, m := range b.messages {
		i := slices.IndexFunc(b.inputs, func(i botInput) bool { return i.ID == m.ID })
		if i >= 0 && !b.inputs[i].Copy && m.Origin == "user" {
			return true
		}
	}
	return false
}

func (s *Supervisor) appendBotReply(ctx context.Context, w *store.Writer, r BotReply) error {
	conv := r.Turn.Conversation
	if r.To != "user" {
		if !strings.HasPrefix(r.To, "bot:") {
			return store.ErrBotConflict
		}
		var err error
		conv, err = w.BotMainConversation(strings.TrimPrefix(r.To, "bot:"))
		if err != nil {
			return err
		}
	}
	router := botchat.Router{Log: s.opt.Log, Now: func() time.Time { return time.UnixMilli(r.At) }}
	_, err := router.AppendOutput(ctx, w, botchat.Output{ConversationID: conv.ID, MessageID: r.MessageID,
		Actor: botchat.Actor{Kind: botchat.ActorBot, ID: r.Turn.Authorization.BotID}, To: r.To,
		ReplyToID: r.ReplyToID, Kind: botchat.KindChat, Body: r.Text})
	return err
}

func (s *Supervisor) botSpecs(ctx context.Context, bot store.Bot, p botchat.BotPerms, mode botchat.TurnMode) ([]provider.ToolSpec, error) {
	role := botchat.Role(bot.Kind)
	var tools []provider.ToolSpec
	var err error
	if s.opt.Bot.Tools != nil {
		tools, err = s.opt.Bot.Tools.Specs(ctx, bot, mode)
		if err != nil {
			return nil, err
		}
	}
	available := map[string]provider.ToolSpec{}
	for _, spec := range tools {
		available[spec.Name] = spec
	}
	available["current_time"] = botTimeSpec()
	for _, spec := range botchat.ToolSpecs(role, mode) {
		if _, ok := available[spec.Name]; ok || spec.Name == "stay_silent" {
			available[spec.Name] = provider.ToolSpec{Name: spec.Name, Description: spec.Description, Schema: spec.Schema}
		}
	}
	var out []provider.ToolSpec
	for _, name := range botchat.P2ToolNames(role, mode) {
		if spec, ok := available[name]; ok && p.AllowsTool(mode, name) {
			out = append(out, spec)
		}
	}
	if s.agentToolsEnabled(role, mode) {
		specs, err := s.opt.Bot.AgentTools.Specs(ctx, bot, mode)
		if err != nil {
			return nil, err
		}
		for _, spec := range specs {
			if s.agentToolName(role, mode, spec.Name) && !slices.ContainsFunc(out, func(t provider.ToolSpec) bool { return t.Name == spec.Name }) {
				out = append(out, spec)
			}
		}
	}
	return out, nil
}

func (s *Supervisor) agentToolsEnabled(role botchat.Role, mode botchat.TurnMode) bool {
	return role == botchat.RoleLead && mode == botchat.ModeChat && s.opt.Bot.AgentTools != nil && s.opt.Log.Store.BotAgentsEnabled()
}

func (s *Supervisor) agentToolName(role botchat.Role, mode botchat.TurnMode, name string) bool {
	return s.agentToolsEnabled(role, mode) && slices.Contains(botchat.P3ToolNames(), name)
}

func botTimeSpec() provider.ToolSpec {
	spec := (tool.CurrentTime{}).Spec()
	spec.Schema = json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
	return spec
}

func botSystem(bot store.Bot, p botchat.BotPerms, mode botchat.TurnMode, specs []provider.ToolSpec) string {
	tools := make([]string, 0, len(specs))
	for _, t := range specs {
		tools = append(tools, t.Name)
	}
	projects := slices.Clone(p.Projects)
	slices.Sort(projects)
	return prompts.Bot(bot.Kind == "supervisor", mode == botchat.ModeTriage, bot.Persona,
		fmt.Sprintf("项目范围：%s\n助手并行上限：%d\n本轮可用工具：%s", strings.Join(projects, "、"), p.MaxParallel, strings.Join(tools, "、")))
}
