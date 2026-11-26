package botchat

import (
	"errors"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Stable errors for tool, HTTP, and effect adapters. Do not include identifiers
// of inaccessible objects in the error text.
var (
	ErrInvalid          = errors.New("invalid")
	ErrDenied           = errors.New("forbidden")
	ErrStaleVersion     = errors.New("stale_version")
	ErrScopeConflict    = errors.New("scope_conflict")
	ErrUnsupportedPhase = errors.New("unsupported_phase")
)

type Role string

const (
	RoleSupervisor Role = "supervisor"
	RoleLead       Role = "lead"
)

func roleOf(id string) Role {
	switch {
	case id == SupervisorID:
		return RoleSupervisor
	case validID(id):
		return RoleLead
	}
	return ""
}

type Operation string

const (
	OpDelegate   Operation = "delegate"
	OpExecute    Operation = "execute"
	OpAutoMerge  Operation = "auto_merge"
	OpTopicMerge Operation = "topic_merge"
)

var scopeOperations = []Operation{OpDelegate, OpExecute, OpAutoMerge, OpTopicMerge}

type ObjectType string

const (
	ObjectProject ObjectType = "project"
	ObjectTopic   ObjectType = "topic"
	ObjectPlan    ObjectType = "plan"
	ObjectTask    ObjectType = "task"
	ObjectFile    ObjectType = "file"
)

var aboutTypes = []ObjectType{ObjectTopic, ObjectPlan, ObjectTask, ObjectFile}

type ObjectRef struct {
	Type ObjectType `json:"type"`
	ID   string     `json:"id"`
}

// Scope is the model-facing shape. Paths are advisory conflict hints in P2;
// they do not establish filesystem permissions or prove sandbox enforcement.
type Scope struct {
	Objects    []ObjectRef `json:"objects"`
	Operations []Operation `json:"operations"`
	Paths      []string    `json:"paths,omitempty"`
}

type ProjectScope struct {
	ProjectID string
	Scope
}

type GrantKind string

const (
	GrantUserMessage  GrantKind = "user_grant"
	GrantPlanApproved GrantKind = "plan_approved"
)

// Turn is the persisted authorization snapshot, not free-form model context.
// InstructionIDs contains only the IDs of instructions actually claimed by this
// turn (not quoted, referenced, historic, or copied messages). ApprovalSeqs is
// the analogous list for explicitly claimed, verified plan approval events.
type Turn struct {
	Mode           TurnMode
	BotID          string
	ProjectID      string
	Generation     int64
	PermVersion    int64
	DirectoryEpoch int64
	GrantIDs       []string
	InstructionIDs []string
	ApprovalSeqs   []int64
}

// UserMessageGrant identifies a root and its actual delivery to the grantee.
// For direct/mention these IDs are identical; for handoff they are root/alias.
type UserMessageGrant struct {
	RootID     string
	DeliveryID string
	Delivery   Delivery
}

type PlanTask struct {
	PlanID  string
	Version int64
	Ordinal int // zero-based task index in the approved version
}

type PlanApproval struct {
	Task           PlanTask
	CurrentVersion int64
	Actor          Actor
	Approved       bool
}

// Grant describes a resolved, structured ceiling from one live source event.
// An instruction grants nothing by itself; derive Scope on the server, never
// copy tool arguments into a grant. Plan approval must come from the owner.
type Grant struct {
	ID        string
	Kind      GrantKind
	BotID     string
	SourceSeq int64
	Scope     ProjectScope
	ExpiresAt time.Time
	Revoked   bool
	User      *UserMessageGrant
	Plan      *PlanApproval
}

// Assignee identifies either the actual lead bot or its configured helper. A
// helper ID is not an agent session address and does not permit message delivery.
type Assignee struct {
	BotID    string
	HelperID string
}

func (a Assignee) isBot() bool    { return roleOf(a.BotID) == RoleLead && a.HelperID == "" }
func (a Assignee) isHelper() bool { return a.BotID == "" && validID(a.HelperID) }

type DelegationState string

const (
	DelegationActive    DelegationState = "active"
	DelegationStopped   DelegationState = "stopped"
	DelegationExpired   DelegationState = "expired"
	DelegationCompleted DelegationState = "completed"
)

type Delegation struct {
	ID, MessageID, ParentID, GrantID string
	IssuerBotID                      string
	Assignee                         Assignee
	Scope                            ProjectScope
	ExpiresAt                        time.Time
	Revision                         int64
	State                            DelegationState
}

// BotPerms is the current effective, resolved policy. Projects is the allowed
// project IDs (for a lead, its only project is ProjectID). Operations and Tools
// are explicit allowlists, with nil meaning none, not all.
type BotPerms struct {
	BotID, ProjectID string
	Version          int64
	Active           bool
	Projects         []string
	Operations       []Operation
	Tools            []string
	Helpers          []string
	MaxParallel      int
	AutoMerge        bool
}

func (p BotPerms) valid() bool {
	return p.Active && p.Version > 0 && (roleOf(p.BotID) == RoleSupervisor && p.ProjectID == "" ||
		roleOf(p.BotID) == RoleLead && validID(p.ProjectID) && p.ProjectID != "misc")
}

func (p BotPerms) project(id string) bool {
	return validID(id) && slices.Contains(p.Projects, id) && (p.BotID == SupervisorID || p.ProjectID == id)
}

// AllowsTool intersects a bot's effective tool allowlist with the P2 role floor.
// An allowed name still needs its operation-specific gate before execution.
func (p BotPerms) AllowsTool(mode TurnMode, name string) bool {
	return p.valid() && slices.Contains(p.Tools, name) && ToolAllowed(roleOf(p.BotID), mode, name)
}

type DirectoryGrant struct {
	Epoch     int64
	Scope     ProjectScope
	ExpiresAt time.Time // zero only for a known, active grant with no expiry
	Active    bool
}

// Stage is supplied by the server entry point, never the model. In particular,
// no model tool can act as the delivery effect that performs auto-merge.
type Stage string

const (
	StageTool     Stage = "tool"
	StageApproval Stage = "approval" // automatic registration for an approved plan task
	StageStart    Stage = "start"
	StageDelivery Stage = "delivery"
	StageMerge    Stage = "merge" // completed P3 candidate; caller binds the exact reviewed tree
)

// ExecutionRules is the live decision from the actual execution path (mode,
// approval/0037 gates, budget, step/idempotency and queue/task state). Missing
// results deny by default. ScopeOK confirms the backend can enforce the
// structured scope (excluding P2 advisory paths). Slots is configured machine
// capacity, not free slots.
type ExecutionRules struct {
	Generation  int64
	Allowed     []Operation
	BudgetOK    bool
	StateOK     bool
	ScopeOK     bool
	Slots       int
	GlobalMerge bool
	MergeGateOK bool
}

// Authorization combines only server-resolved facts plus the requested scope
// and deadline. Objects maps each object in the request AND all ceilings to its
// actual project (including related IDs such as plan/topic/dependencies).
// Chain is in root-to-leaf order; it is not discovered from model arguments.
// Apply the gate with live facts at the side-effect boundary, under the caller's
// transaction/lock; this pure function does not make stale data safe to use.
type Authorization struct {
	Now       time.Time
	Stage     Stage
	Operation Operation
	Turn      Turn
	Perms     BotPerms
	Grant     Grant
	Chain     []Delegation
	Directory DirectoryGrant
	Rules     ExecutionRules
	ProjectID string
	Objects   map[ObjectRef]string
	Targets   []ObjectRef
	Assignee  Assignee
	Recipient BotPerms  // current destination lead, only for sup -> lead
	PlanTask  *PlanTask // actual project plan/task, not the requested plan ID
	QuoteID   string
	NewScope  *Scope    // only for OpDelegate
	Deadline  time.Time // only for OpDelegate
}

// Authorize checks structured delegation, work start/delivery and explicit
// topic merge. It never registers, dispatches or commits any action.
func Authorize(a Authorization) error {
	p, t, op := a.Perms, a.Turn, a.Operation
	if !p.valid() || t.BotID != p.BotID || t.ProjectID != p.ProjectID || a.ProjectID == "misc" || !p.project(a.ProjectID) {
		return ErrDenied
	}
	if t.Generation <= 0 || t.Generation != a.Rules.Generation || t.PermVersion != p.Version ||
		t.DirectoryEpoch <= 0 || t.DirectoryEpoch != a.Directory.Epoch {
		return ErrStaleVersion
	}
	if t.Mode != ModeChat || !a.Rules.BudgetOK || !a.Rules.StateOK || !a.Rules.ScopeOK ||
		!slices.Contains(a.Rules.Allowed, op) || !slices.Contains(p.Operations, op) || !a.Directory.Active ||
		!a.Directory.ExpiresAt.IsZero() && !live(a.Now, a.Directory.ExpiresAt) || !slices.Contains(t.GrantIDs, a.Grant.ID) {
		return ErrDenied
	}
	if !validScope(a.Directory.Scope, a.ProjectID, a.Objects) || len(a.Targets) == 0 {
		return ErrScopeConflict
	}
	ceiling, deadline, err := activeChain(a.Now, a.ProjectID, a.Grant, a.Chain, a.Objects)
	if err != nil {
		return err
	}
	g := a.Grant
	if g.Kind == GrantPlanApproved && (a.PlanTask == nil || *a.PlanTask != g.Plan.Task || p.BotID == SupervisorID ||
		!slices.Contains(a.Targets, ObjectRef{Type: ObjectPlan, ID: g.Plan.Task.PlanID})) {
		return ErrDenied
	}
	parent, hasParent := leaf(a.Chain)
	boundBot := g.BotID
	if hasParent {
		boundBot = parent.Assignee.BotID
		if parent.Assignee.isHelper() {
			boundBot = parent.IssuerBotID
		}
	}
	if boundBot != p.BotID || !slices.Contains(ceiling.Operations, op) || !slices.Contains(a.Directory.Scope.Operations, op) ||
		!covers(ceiling.Objects, a.Targets) || !covers(a.Directory.Scope.Objects, a.Targets) {
		return ErrDenied
	}
	if op != OpDelegate && (a.NewScope != nil || !a.Deadline.IsZero() || a.QuoteID != "") {
		return ErrInvalid
	}
	switch op {
	case OpDelegate:
		allowed := a.Stage == StageTool && p.AllowsTool(t.Mode, "delegate") ||
			a.Stage == StageApproval && g.Kind == GrantPlanApproved && !hasParent && p.AllowsTool(t.Mode, "plan_start")
		if !allowed || !a.hasInstruction(parent, hasParent) {
			return ErrDenied
		}
		if g.Kind == GrantUserMessage {
			if (p.BotID == SupervisorID || a.QuoteID != "") && a.QuoteID != g.User.RootID {
				return RefuseTool(RefusalInvalidDelegateQuote, ErrDenied)
			}
		} else if a.QuoteID != "" { // a plan approval is not a user quote
			return RefuseTool(RefusalInvalidDelegateQuote, ErrDenied)
		}
		recipient := p
		switch {
		case p.BotID == SupervisorID && !hasParent && a.Assignee.isBot():
			recipient = a.Recipient
			if !recipient.valid() || recipient.BotID != a.Assignee.BotID || !recipient.project(a.ProjectID) {
				return ErrDenied
			}
		case p.BotID != SupervisorID && (!hasParent || parent.Assignee.isBot()) && a.Assignee.isHelper():
			if !slices.Contains(p.Helpers, a.Assignee.HelperID) || ParallelLimit(p.MaxParallel, a.Rules.Slots) == 0 {
				return ErrDenied
			}
		default:
			return ErrDenied
		}
		if a.NewScope == nil || !live(a.Now, a.Deadline) || a.Deadline.After(deadline) ||
			!a.Directory.ExpiresAt.IsZero() && a.Deadline.After(a.Directory.ExpiresAt) ||
			!validScope(ProjectScope{a.ProjectID, *a.NewScope}, a.ProjectID, a.Objects) || !covers(a.NewScope.Objects, a.Targets) {
			return ErrScopeConflict
		}
		if a.Assignee.isHelper() && (slices.Contains(a.NewScope.Operations, OpDelegate) || slices.Contains(a.NewScope.Operations, OpTopicMerge)) {
			return RefuseTool(RefusalHelperScopeTooBroad, ErrScopeConflict)
		}
		if !covers(ceiling.Operations, a.NewScope.Operations) || !covers(a.Directory.Scope.Operations, a.NewScope.Operations) ||
			!covers(recipient.Operations, a.NewScope.Operations) || (slices.Contains(a.NewScope.Operations, OpAutoMerge) && !recipient.AutoMerge) {
			if a.Assignee.isHelper() {
				return RefuseTool(RefusalHelperScopeTooBroad, ErrScopeConflict)
			}
			return ErrScopeConflict
		}
		if !scopeWithin(*a.NewScope, ceiling) || !scopeWithin(*a.NewScope, a.Directory.Scope.Scope) {
			return ErrScopeConflict
		}
	case OpExecute, OpAutoMerge:
		if !hasParent || !parent.Assignee.isHelper() || a.Assignee != parent.Assignee || p.BotID == SupervisorID ||
			!slices.Contains(p.Helpers, a.Assignee.HelperID) || ParallelLimit(p.MaxParallel, a.Rules.Slots) == 0 {
			return ErrDenied
		}
		if op == OpExecute {
			if a.Stage != StageStart && a.Stage != StageDelivery {
				return ErrDenied
			}
		} else if (a.Stage != StageDelivery && a.Stage != StageMerge) || !p.AutoMerge || !a.Rules.GlobalMerge || !a.Rules.MergeGateOK {
			return ErrDenied
		}
	case OpTopicMerge:
		if a.Stage != StageTool || p.BotID == SupervisorID || a.Assignee != (Assignee{}) || g.Kind != GrantUserMessage ||
			!p.AllowsTool(t.Mode, "topic_merge") || len(a.Targets) != 2 || a.Targets[0] == a.Targets[1] ||
			a.Targets[0].Type != ObjectTopic || a.Targets[1].Type != ObjectTopic ||
			(hasParent && parent.Assignee.isHelper()) || !a.hasInstruction(parent, hasParent) {
			return ErrDenied
		}
	default:
		return ErrDenied
	}
	return nil
}

func (a Authorization) hasInstruction(parent Delegation, hasParent bool) bool {
	if hasParent {
		return parent.Assignee.isBot() && slices.Contains(a.Turn.InstructionIDs, parent.MessageID)
	}
	if a.Grant.Kind == GrantUserMessage {
		return slices.Contains(a.Turn.InstructionIDs, a.Grant.User.DeliveryID)
	}
	return slices.Contains(a.Turn.ApprovalSeqs, a.Grant.SourceSeq)
}

func activeChain(now time.Time, project string, g Grant, chain []Delegation, objects map[ObjectRef]string) (Scope, time.Time, error) {
	if len(chain) > 2 || !validID(project) || project == "misc" || !validID(g.ID) || roleOf(g.BotID) == "" ||
		g.SourceSeq <= 0 || g.Revoked || !live(now, g.ExpiresAt) {
		return Scope{}, time.Time{}, ErrDenied
	}
	if !validScope(g.Scope, project, objects) {
		return Scope{}, time.Time{}, ErrScopeConflict
	}
	switch g.Kind {
	case GrantUserMessage:
		if g.Plan != nil || !validUserSource(g.BotID, g.User) {
			return Scope{}, time.Time{}, ErrDenied
		}
	case GrantPlanApproved:
		if g.User != nil || !validPlanSource(g.Plan, g.Scope.Objects) || roleOf(g.BotID) != RoleLead {
			return Scope{}, time.Time{}, ErrDenied
		}
	default:
		return Scope{}, time.Time{}, ErrDenied
	}
	ceiling, expires, issuer, parentID := g.Scope.Scope, g.ExpiresAt, g.BotID, ""
	for i, d := range chain {
		if !validID(d.ID) || !validID(d.MessageID) || d.ID == parentID || d.ParentID != parentID ||
			d.GrantID != g.ID || issuer == "" || d.IssuerBotID != issuer || d.Revision <= 0 ||
			d.State != DelegationActive || !live(now, d.ExpiresAt) || d.ExpiresAt.After(expires) ||
			!slices.Contains(ceiling.Operations, OpDelegate) {
			return Scope{}, time.Time{}, ErrDenied
		}
		if !(issuer == SupervisorID && d.Assignee.isBot() || issuer != SupervisorID && d.Assignee.isHelper() && i == len(chain)-1) {
			return Scope{}, time.Time{}, ErrDenied
		}
		if !validScope(d.Scope, project, objects) || !scopeWithin(d.Scope.Scope, ceiling) ||
			d.Assignee.isHelper() && (slices.Contains(d.Scope.Operations, OpDelegate) || slices.Contains(d.Scope.Operations, OpTopicMerge)) {
			return Scope{}, time.Time{}, ErrScopeConflict
		}
		ceiling, expires, issuer, parentID = d.Scope.Scope, d.ExpiresAt, d.Assignee.BotID, d.ID
	}
	return ceiling, expires, nil
}

func validUserSource(botID string, u *UserMessageGrant) bool {
	if u == nil || !validID(u.RootID) || !validID(u.DeliveryID) || u.Delivery.Recipient != (Actor{Kind: ActorBot, ID: botID}) ||
		u.Delivery.Kind == KindSteer || u.Delivery.Kind == KindStop || ClassifyAuthority(u.Delivery) != Instruction {
		return false
	}
	if u.Delivery.Route == RouteHandoff {
		return u.RootID == u.Delivery.Handoff.RootMessageID && u.RootID != u.DeliveryID
	}
	return u.Delivery.Actor.Kind == ActorUser && u.RootID == u.DeliveryID
}

func validPlanSource(p *PlanApproval, objects []ObjectRef) bool {
	return p != nil && p.Actor == (Actor{Kind: ActorUser, ID: "user"}) && p.Approved &&
		validID(p.Task.PlanID) && p.Task.Version > 0 && p.Task.Version == p.CurrentVersion && p.Task.Ordinal >= 0 &&
		slices.Contains(objects, ObjectRef{Type: ObjectPlan, ID: p.Task.PlanID})
}

// Control checks P2 steer/stop against the current delegation revision. For
// stop, revoke and invalidate active bot turns atomically after this check.
// For steer, apply only the given narrower fields and increment the revision.
type Control struct {
	Now                            time.Time
	Actor                          Actor
	Kind                           MessageKind
	ExpectedRevision               int64
	Generation, ExpectedGeneration int64
	Grant                          Grant
	Chain                          []Delegation
	Objects                        map[ObjectRef]string
	Scope                          *Scope
	Deadline                       time.Time
}

func CheckControl(c Control) error {
	d, ok := leaf(c.Chain)
	if !ok || !c.Actor.participant() || c.Actor.Kind != ActorUser && c.Actor != (Actor{Kind: ActorBot, ID: d.IssuerBotID}) {
		return ErrDenied
	}
	if c.Kind != KindSteer && c.Kind != KindStop {
		return ErrInvalid
	}
	if d.Assignee.isHelper() {
		return ErrUnsupportedPhase
	}
	if !d.Assignee.isBot() || d.IssuerBotID != SupervisorID {
		return ErrDenied
	}
	if c.Generation <= 0 || c.Generation != c.ExpectedGeneration || c.ExpectedRevision != d.Revision {
		return ErrStaleVersion
	}
	_, expires, err := activeChain(c.Now, d.Scope.ProjectID, c.Grant, c.Chain, c.Objects)
	if err != nil {
		return err
	}
	if c.Kind == KindStop && (c.Scope != nil || !c.Deadline.IsZero()) {
		return ErrInvalid
	}
	if c.Scope != nil && (!validScope(ProjectScope{d.Scope.ProjectID, *c.Scope}, d.Scope.ProjectID, c.Objects) || !scopeWithin(*c.Scope, d.Scope.Scope)) ||
		!c.Deadline.IsZero() && (!live(c.Now, c.Deadline) || c.Deadline.After(expires)) {
		return ErrScopeConflict
	}
	return nil
}

func leaf(chain []Delegation) (Delegation, bool) {
	if len(chain) == 0 {
		return Delegation{}, false
	}
	return chain[len(chain)-1], true
}

func live(now, expiry time.Time) bool { return !now.IsZero() && expiry.After(now) }

func covers[T comparable](ceiling, values []T) bool {
	for _, v := range values {
		if !slices.Contains(ceiling, v) {
			return false
		}
	}
	return true
}

func validScope(s ProjectScope, project string, objects map[ObjectRef]string) bool {
	if project == "" || s.ProjectID != project || !scopeShape(s.Scope) {
		return false
	}
	for _, ref := range s.Objects {
		if objects[ref] != project || ref.Type == ObjectProject && ref.ID != project {
			return false
		}
	}
	return true
}

func scopeShape(s Scope) bool {
	if len(s.Objects) == 0 || len(s.Objects) > maxObjects || len(s.Operations) == 0 || !unique(s.Objects) ||
		!unique(s.Operations) || !covers(scopeOperations, s.Operations) || len(s.Paths) > maxPaths || !unique(s.Paths) {
		return false
	}
	for _, ref := range s.Objects {
		if !validID(ref.ID) || ref.Type != ObjectProject && !slices.Contains(aboutTypes, ref.Type) {
			return false
		}
	}
	for _, p := range s.Paths {
		if p == "." || !validText(p, maxPathRunes) || path.IsAbs(p) ||
			path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") || strings.ContainsAny(p, `\:*?"<>|`) || strings.ContainsFunc(p, unicode.IsControl) {
			return false
		}
	}
	return true
}

// ScopeWithin reports whether a well-formed scope is contained in a
// well-formed ceiling. It does not resolve project or object ownership.
func ScopeWithin(s, ceiling Scope) bool {
	return scopeShape(s) && scopeShape(ceiling) && scopeWithin(s, ceiling)
}

func scopeWithin(s, ceiling Scope) bool {
	if !covers(ceiling.Objects, s.Objects) || !covers(ceiling.Operations, s.Operations) {
		return false
	}
	if len(ceiling.Paths) == 0 {
		return true
	}
	if len(s.Paths) == 0 {
		return false
	}
	for _, p := range s.Paths {
		if !slices.ContainsFunc(ceiling.Paths, func(parent string) bool { return parent == p || strings.HasPrefix(p, parent+"/") }) {
			return false
		}
	}
	return true
}

// ParallelLimit does not replace P2's one-active-run-per-project rule.
func ParallelLimit(botLimit, slots int) int {
	if botLimit < 0 || botLimit > 10 || slots < 0 {
		return 0
	}
	return min(botLimit, slots)
}

type ReadKind string

const (
	ReadProject        ReadKind = "project"
	ReadTopic          ReadKind = "topic"
	ReadPlan           ReadKind = "plan"
	ReadTask           ReadKind = "task"
	ReadTeam           ReadKind = "team"
	ReadSegmentSummary ReadKind = "segment_summary"
	ReadConversation   ReadKind = "conversation"
	ReadLegacy         ReadKind = "legacy"
	ReadMessage        ReadKind = "message"
	ReadMemory         ReadKind = "memory"
)

// ReadTarget is resolved per hit/object, including alias roots. Visible means
// the route, membership, legacy linkage and business object checks passed;
// InvolvesBot is for a message actually sent by/to this bot, never a cc, quote,
// or reference. Text uses conversation/message kind, not project metadata kind.
type ReadTarget struct {
	Kind             ReadKind
	BotID            string // owning bot for conversation, old segment, message, summary
	ProjectID        string // empty means global, not an unresolved project
	Visible          bool
	InvolvesBot      bool
	GlobalPreference bool // trusted memory kind, never inferred from body
}

// CanRead is the D6 boundary for tools, environment, summaries and recall.
func CanRead(p BotPerms, r ReadTarget) bool {
	if !p.valid() || !r.Visible || r.ProjectID != "" && !p.project(r.ProjectID) {
		return false
	}
	switch r.Kind {
	case ReadProject, ReadTopic, ReadPlan, ReadTask, ReadTeam:
		return r.ProjectID != ""
	case ReadSegmentSummary:
		if r.BotID == p.BotID {
			return r.ProjectID == p.ProjectID
		}
		return p.BotID == SupervisorID && r.ProjectID != "" && roleOf(r.BotID) == RoleLead
	case ReadConversation, ReadLegacy:
		return r.BotID == p.BotID && r.ProjectID == p.ProjectID
	case ReadMessage:
		return r.BotID == p.BotID && r.ProjectID == p.ProjectID ||
			p.BotID == SupervisorID && r.InvolvesBot && r.ProjectID != "" && roleOf(r.BotID) == RoleLead
	case ReadMemory:
		if p.BotID == SupervisorID {
			return r.ProjectID == ""
		}
		return r.ProjectID == p.ProjectID || r.ProjectID == "" && r.GlobalPreference
	}
	return false
}

// CanWriteMemory covers save/update and forget. For an existing ID, callers
// re-resolve its real scope and pass whether it remains visible and writable.
func CanWriteMemory(p BotPerms, scope string, writable bool) bool {
	return p.valid() && writable && scope == p.ProjectID && (p.BotID == SupervisorID || p.project(scope))
}

// CanLearnPreference is for automatic summary/memory extraction. A real user
// original can be evidence; a quote, tool result or superior bot cannot.
func CanLearnPreference(d Delivery) bool {
	return d.Recipient.Kind == ActorBot && ClassifyAuthority(d) == Instruction &&
		(d.Actor.Kind == ActorUser || d.Route == RouteHandoff)
}

func validText(s string, limit int) bool {
	return utf8.ValidString(s) && strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= limit && !strings.ContainsRune(s, 0)
}

func validID(s string) bool {
	return validText(s, maxIDRunes) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func unique[T comparable](values []T) bool {
	seen := make(map[T]bool, len(values))
	for _, value := range values {
		if seen[value] {
			return false
		}
		seen[value] = true
	}
	return true
}
