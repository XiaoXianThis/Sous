package supervisor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// TurnDriver makes decisions using one frozen snapshot. It never receives the
// Hub's claim, writer, authorization roots, or durable ledger handles.
// A returning driver must no longer use the turn's leased services.
type TurnDriver interface {
	RunTurn(context.Context, TurnInput, ToolCatalog, ToolExecutor) TurnResult
}

type TurnInput struct {
	References     map[string]InboxReferences
	SegmentSummary string
	Inbox          []store.InboxItem
	Environment    EnvironmentSnapshot
	History        []store.InboxItem
	Checkpoint     TurnCheckpoint
	Role           botchat.Role
	Mode           botchat.TurnMode
}

// TurnCheckpoint identifies the Hub's replayable input, not a driver session.
// A session can cache it, but does not own the tool ledger or intake receipts.
type TurnCheckpoint struct {
	ConversationID                                      string
	TurnNo, Generation, HistoryThrough, SegmentRevision int64
	Resumed                                             bool
}

// References augment the shared inbox envelope without lending the driver
// a new authorization root. Attachments are metadata, not host paths.
type InboxReferences struct {
	OriginalMessageID, QuoteID, ReplyToID string
	Refs                                  []string
	AttachmentIDs                         []string
}

// CollaborationQueueSnapshot is the Hub preview validated again when the
// turn is claimed. It contains summary records, not original message bodies.
// The separate Inbox contains at most one coalesced collaboration wake item.
type CollaborationQueueSnapshot struct {
	Total      int               `json:"total"`
	Pending    []store.InboxItem `json:"pending"`
	Expired    []string          `json:"expired"`
	Superseded []string          `json:"superseded"`
	Dropped    []string          `json:"dropped"`
}

type EnvironmentSnapshot struct {
	CollaborationQueue *CollaborationQueueSnapshot `json:"collaboration_queue,omitempty"`
	Receipts           map[string]DeliveryReceipt  `json:"receipts,omitempty"`
	Revision           int64                       `json:"revision"`
	At                 int64                       `json:"at"`
	Projects           []EnvironmentProject        `json:"projects,omitempty"`
	Pending            int                         `json:"pending,omitempty"`
	Todos              []EnvironmentTodo           `json:"todos,omitempty"`
}

type EnvironmentProject struct {
	ID, Name, Summary string
	Team              []BotTeamItem
	Capacity          *EnvironmentCapacity
}

type EnvironmentCapacity struct{ Configured, Free, Limit, Headroom int }

type EnvironmentTodo struct {
	ID, Kind, ConversationID, MessageID            string
	QuestionID, ParentQuestionID, ResolutionSource string
	Deadline                                       int64
}

// DeliveryReceipt holds independent stages; one state is not proof of another.
type DeliveryReceipt struct {
	EnqueuedAt, DeliveredAt, AckedAt, ProcessedAt, RepliedAt int64
	InvalidReason                                            string
}

// ToolCatalog is scoped to this turn. Specs returns a detached copy, so a
// driver cannot grant itself tools by editing the schema it was given.
type ToolCatalog struct{ specs []provider.ToolSpec }

func (c ToolCatalog) Specs() []provider.ToolSpec {
	return cloneToolSpecs(c.specs)
}

// ToolExecutor is a leased Hub capability. BeginModelCall admits one upstream
// request against the durable per-turn model budget; StreamModel is the only
// model entry point and consumes an admission once, including failed requests.
// ProxyModel is the equivalent atomic admission + metered execution for HTTP
// adapters; local discovery and malformed requests do not spend an admission.
type ToolExecutor interface {
	BeginModelCall(context.Context) (int, error)
	StreamModel(context.Context, int, provider.Request, func(provider.Delta)) (provider.Response, error)
	ProxyModel(context.Context, string, []byte) provider.Served
	Execute(context.Context, TurnToolBatch) ([]TurnToolResult, error)
}

type TurnToolBatch struct {
	Calls   []provider.ToolCall
	HasText bool // true if the model also emitted prose in this batch
}

type TurnToolResult struct {
	botResult
	Origin string
	Silent bool
}

// TurnResult has no mechanism to publish text. Drivers speak through checked
// reply/send tools. TailText is retained only long enough to hash diagnostics.
type TurnResult struct {
	Err      error
	TailText string
}

// The Hub owns mutable counters; changing drivers cannot reset any limit. Tool
// call ordinals deliberately restart when replaying a persisted checkpoint.
type turnExecutor struct {
	cancel                context.CancelCauseFunc
	mu                    sync.Mutex
	modelMu               sync.Mutex // serialize provider streams separately from tool execution
	s                     *Supervisor
	work                  botWork
	ctx                   context.Context
	ordinal, reported     int
	seen                  map[string]int
	asked, silent, closed bool
	retrying              bool
	failure               error
	admitted              map[int]bool
	legacyReply           string // written only by the private builtin adapter
}

func (e *turnExecutor) usable(ctx context.Context) error {
	if err := e.ctx.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.failure != nil {
		return e.failure
	}
	if e.closed || e.silent || e.retrying {
		return errBotStale
	}
	return nil
}

func (e *turnExecutor) BeginModelCall(ctx context.Context) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.usable(ctx); err != nil {
		return 0, err
	}
	n, err := e.s.reserveProxyModelCall(e.ctx, e.work)
	if err != nil {
		e.failure = err
		if errors.Is(err, errBotBudget) {
			e.cancel(err)
		}
		return 0, err
	}
	e.admitted[n] = true
	e.s.mu.Lock()
	e.s.active[e.work.bot.ID].Step = n
	e.s.mu.Unlock()
	return n, nil
}

func (e *turnExecutor) StreamModel(ctx context.Context, n int, req provider.Request, emit func(provider.Delta)) (provider.Response, error) {
	return e.streamModel(ctx, n, req, emit, false)
}

func (e *turnExecutor) streamModel(ctx context.Context, n int, req provider.Request, emit func(provider.Delta), proxied bool) (provider.Response, error) {
	e.modelMu.Lock()
	defer e.modelMu.Unlock()
	e.mu.Lock()
	err := e.usable(ctx)
	if err == nil && !e.admitted[n] {
		err = errBotStale
	}
	if err == nil {
		delete(e.admitted, n)
	}
	e.mu.Unlock()
	if err != nil {
		return provider.Response{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(e.ctx, cancel)()
	resp, err := e.streamWithModelRetry(ctx, n, req, emit)
	if proxied && err != nil {
		// Record the result before releasing modelMu: a Guest timeout can
		// return from RunTurn without waiting for its HTTP response handler.
		e.mu.Lock()
		if e.failure == nil {
			e.failure = err
		}
		e.mu.Unlock()
	}
	return resp, err
}

func (e *turnExecutor) ProxyModel(ctx context.Context, path string, body []byte) provider.Served {
	if err := e.proxyFence(ctx, false); err != nil {
		return stoppedBotProxy(err)
	}
	var limits provider.ServeLimits
	if runtimeDriverID(e.work.bot.Driver) == botdriver.DriverCodex {
		if path != "/v1/responses" && path != "/v1/models" {
			return provider.Served{Status: 404, ContentType: "application/json", Body: []byte(`{"error":{"code":"not_found"}}`)}
		}
		limits.OnlyFunctionNamespace = "mcp__sous"
	}
	model := &leasedModel{e: e}
	out := provider.ServeHTTPBody(ctx, model, e.s.opt.Model, "", path, body, limits)
	// ServeHTTPBody buffers the full body, including SSE. Never release a late
	// result to the Guest, even if the stop listener has not delivered cancel.
	if err := e.proxyFence(ctx, model.failure != nil); err != nil {
		return stoppedBotProxy(err)
	}
	return out
}

func (e *turnExecutor) proxyFence(ctx context.Context, returningFailure bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if cause := context.Cause(e.ctx); cause != nil {
		return cause
	}
	if returningFailure {
		// The proxy can return its own failure, but not past the Guest or Hub
		// lifetime, nor past a new control or authority boundary.
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.closed || e.silent || e.retrying {
			return errBotStale
		}
	} else if err := e.usable(ctx); err != nil {
		return err
	}
	_, _, err := e.s.opt.Log.Store.Write(ctx, func(w *store.Writer) error {
		return e.s.liveBotTurn(ctx, w, e.work)
	})
	if errors.Is(err, errBotStale) {
		e.failure = err
	}
	if cause := context.Cause(e.ctx); cause != nil {
		return cause
	}
	return err
}

type leasedModel struct {
	e       *turnExecutor
	failure error
}

func (m *leasedModel) Name() string { return m.e.s.opt.Provider.Name() }
func (m *leasedModel) Stream(ctx context.Context, req provider.Request, emit func(provider.Delta)) (provider.Response, error) {
	n, err := m.e.BeginModelCall(ctx)
	if err != nil {
		return provider.Response{}, err
	}
	resp, err := m.e.streamModel(ctx, n, req, emit, true)
	m.failure = err
	return resp, err
}

func (e *turnExecutor) Execute(ctx context.Context, batch TurnToolBatch) ([]TurnToolResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.usable(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(e.ctx, cancel)()
	out := make([]TurnToolResult, 0, min(len(batch.Calls), MaxSteps))
	setTool := func(name string) {
		e.s.mu.Lock()
		e.s.active[e.work.bot.ID].Tool = name
		e.s.mu.Unlock()
	}
	defer setTool("")
	if len(batch.Calls) > MaxSteps-e.ordinal {
		e.failure = errBotToolBudget
		e.cancel(e.failure)
		return nil, e.failure
	}
	for _, call := range batch.Calls {
		setTool(call.Name)
		hash := botArgsHash(call.Args)
		key := call.Name + "\x00" + hash
		e.seen[key]++
		silent := call.Name == silentSpec.Name && len(batch.Calls) == 1 && !batch.HasText
		result, err := e.s.runBotTool(ctx, e.work, e.ordinal, call, hash, e.reported, silent, e.asked, e.seen[key])
		if err != nil {
			e.failure = err
			return nil, err
		}
		e.ordinal++
		e.asked = e.asked || call.Name == "ask" && !result.IsError
		e.reported += result.NewMessages
		e.silent = silent && !result.IsError
		origin := "tool"
		role, mode := botchat.Role(e.work.bot.Kind), botchat.TurnMode(e.work.turn.Mode)
		if botchat.ToolAllowed(role, mode, call.Name) || e.s.agentToolName(role, mode, call.Name) &&
			slices.ContainsFunc(e.work.req.Tools, func(t provider.ToolSpec) bool { return t.Name == call.Name }) {
			origin += ":" + call.Name
		}
		out = append(out, TurnToolResult{botResult: result, Origin: origin, Silent: e.silent})
	}
	return out, nil
}

var errBotToolBudget = errors.New("bot tool call budget exhausted")

// Copy the immutable checkpoint payload before giving it to a driver.
func cloneEnvironment(e EnvironmentSnapshot) EnvironmentSnapshot {
	e.Projects = slices.Clone(e.Projects)
	for i := range e.Projects {
		project := &e.Projects[i]
		project.Team = slices.Clone(project.Team)
		if project.Capacity != nil {
			capacity := *project.Capacity
			project.Capacity = &capacity
		}
	}
	e.Todos = slices.Clone(e.Todos)
	e.Receipts = maps.Clone(e.Receipts)
	if e.CollaborationQueue != nil {
		q := *e.CollaborationQueue
		q.Pending, q.Expired = slices.Clone(q.Pending), slices.Clone(q.Expired)
		q.Superseded, q.Dropped = slices.Clone(q.Superseded), slices.Clone(q.Dropped)
		e.CollaborationQueue = &q
	}
	return e
}

func cloneToolSpecs(specs []provider.ToolSpec) []provider.ToolSpec {
	out := slices.Clone(specs)
	for i := range out {
		out[i].Schema = slices.Clone(out[i].Schema)
	}
	return out
}

func runtimeDriverID(id string) string {
	if id == "" {
		return store.BuiltinBotDriver
	}
	return id
}

func (s *Supervisor) botDriverAvailable(ctx context.Context, b store.Bot) bool {
	if runtimeDriverID(b.Driver) == store.BuiltinBotDriver {
		return provider.Usable(ctx, s.opt.Provider)
	}
	driver := s.opt.Bot.Drivers[b.Driver]
	if gated, ok := driver.(interface{ available(botchat.Role) bool }); ok && !gated.available(botchat.Role(b.Kind)) {
		return false
	}
	return driver != nil && provider.Usable(ctx, s.opt.Provider)
}

func (b botWork) driverInput() TurnInput {
	input := b.input
	input.Inbox = slices.Clone(input.Inbox)
	input.History = slices.Clone(input.History)
	input.References = maps.Clone(input.References)
	for id, r := range input.References {
		r.Refs, r.AttachmentIDs = slices.Clone(r.Refs), slices.Clone(r.AttachmentIDs)
		input.References[id] = r
	}
	if b.snapshot.Environment != nil {
		input.Environment = cloneEnvironment(*b.snapshot.Environment)
	} else {
		input.Environment.Revision = b.snapshot.Through
	}
	input.Role, input.Mode = botchat.Role(b.bot.Kind), botchat.TurnMode(b.turn.Mode)
	input.Checkpoint = TurnCheckpoint{ConversationID: b.conv.ID, TurnNo: b.turn.TurnNo, Generation: b.turn.InputSeq, HistoryThrough: b.snapshot.Through, SegmentRevision: b.snapshot.SegmentSeq, Resumed: b.restored}
	return input
}

func makeDriverInbox(b botWork) []store.InboxItem {
	// The collaboration claim consists only of coalescing wake markers. Hub
	// checkpoints one summary for them; never give drivers each wake nor the
	// underlying private messages as independent work.
	if item := b.snapshot.CollaborationInboxItem; item != nil {
		return []store.InboxItem{*item}
	}
	out := make([]store.InboxItem, 0, len(b.inputs))
	messages := make(map[string]store.ConversationMessage, len(b.messages))
	for _, m := range b.messages {
		messages[m.ID] = m
	}
	for _, i := range b.inputs {
		if i.Signal {
			out = append(out, store.InboxItem{ID: i.ID, Seq: i.Seq, Ref: fmt.Sprintf("#%d", i.Seq), ConversationID: b.conv.ID,
				Actor: "system", Authority: string(botchat.Data), Intent: "signal", Priority: "normal"})
		} else if m, ok := messages[i.ID]; ok {
			out = append(out, driverInboxMessage(m, i.Authority, i.Copy))
		}
	}
	return out
}

func driverInboxMessage(m store.ConversationMessage, authority string, copy bool) store.InboxItem {
	priority := "normal"
	if !m.Urgent && m.BotKind == "info" {
		priority = "low"
	}
	if authority == string(botchat.Instruction) && (m.BotKind == "steer" || m.BotKind == "stop") {
		priority = "interrupt"
	}
	body := m.Content
	if notice := m.TaskReportNotice(); notice != "" {
		body, authority = notice, string(botchat.Data)
	}
	return store.InboxItem{ID: m.ID, Seq: m.Seq, Ref: fmt.Sprintf("#%d", m.Seq), ConversationID: m.ConversationID,
		Actor: m.From, Authority: authority, Intent: m.BotKind, Priority: priority, Body: body, Copy: copy}
}

func inboxReferences(m store.ConversationMessage) InboxReferences {
	x := InboxReferences{OriginalMessageID: m.OriginalMessageID, QuoteID: m.QuoteID, ReplyToID: m.ReplyToID, Refs: slices.Clone(m.Refs)}
	for _, a := range m.Attachments {
		x.AttachmentIDs = append(x.AttachmentIDs, a.ID)
	}
	return x
}
