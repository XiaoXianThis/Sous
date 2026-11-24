package event

// Topics and plans (work/specs/autopilot-desktop/topics-and-plans.md,
// decision 0034): outside material comes in as signals, the lead triages
// them into project topics, a topic is discussed in a thread of its own and
// matures into a plan the user approves once.
const (
	SignalReceived Type = "signal.received"
	// SignalTriaged records the triage of a signal: ignored, into a topic,
	// waiting for the user, or back to pending (restored by the user).
	SignalTriaged Type = "signal.triaged"

	// TopicOpened starts a project topic; its discussion thread is created
	// in the same write (thread.created, kind topic).
	TopicOpened Type = "topic.opened"
	// TopicBoard updates the board card the lead keeps for a project topic.
	TopicBoard  Type = "topic.board"
	TopicLinked Type = "topic.linked"
	TopicMerged Type = "topic.merged"
	TopicEnd    Type = "topic.closed"

	PlanDrafted   Type = "plan.drafted"
	PlanRevised   Type = "plan.revised"
	PlanSubmitted Type = "plan.submitted"
	PlanApproved  Type = "plan.approved"
	PlanRejected  Type = "plan.rejected"
	PlanStarted   Type = "plan.started"
	PlanCompleted Type = "plan.completed"
	PlanCommented Type = "plan.commented"
)

// Thread kinds and message kinds of topics and plans.
const (
	KindTopic  = "topic"  // a project topic's discussion thread
	KindTriage = "triage" // the hidden thread where the lead triages signals

	KindTriageSummary = "triage_summary" // main chat: what a triage did
	KindPlanReview    = "plan_review"    // main chat and topic: a plan waits for the user
	KindPlanStatus    = "plan_status"    // a plan was approved, rejected, started or completed
	KindTopicDone     = "topic_done"     // main chat: a topic ended

	TriggerTriage = "triage"
)

// Signal triage results.
const (
	SignalPending   = "pending"
	SignalIgnored   = "ignored"
	SignalTopic     = "topic"      // into a topic
	SignalNeedsUser = "needs_user" // the lead is unsure; the user decides
)

// Project topic stages.
const (
	StageDiscussing = "discussing"
	StagePlanned    = "planned" // a plan waits for the user
	StageExecuting  = "executing"
	StageResolved   = "resolved"
	StageEnded      = "ended" // closed with a reason other than resolved
)

// Plan states.
const (
	PlanDraft      = "draft"
	PlanPending    = "pending" // submitted, waiting for the user
	PlanApprovedSt = "approved"
	PlanExecuting  = "executing"
	PlanDone       = "done"
	PlanRejectedSt = "rejected"
	PlanSuperseded = "superseded"
)

type SignalPayload struct {
	SignalID    string   `json:"signal_id"`
	ProjectID   string   `json:"project_id,omitempty"`
	Source      string   `json:"source"`
	ExternalID  string   `json:"external_id,omitempty"`
	Author      string   `json:"author,omitempty"`
	URL         string   `json:"url,omitempty"`
	Content     string   `json:"content"`
	Attachments []string `json:"attachments,omitempty"`
	Fingerprint string   `json:"fingerprint"`
	Urgent      bool     `json:"urgent,omitempty"`
}

type SignalTriagedPayload struct {
	SignalID string `json:"signal_id"`
	Result   string `json:"result"`
	TopicID  string `json:"topic_id,omitempty"`
	// ProjectID assigns a signal that came in without a project.
	ProjectID string `json:"project_id,omitempty"`
	Kind      string `json:"kind,omitempty"`    // bug / feature / question / praise / noise / other
	Urgency   string `json:"urgency,omitempty"` // high / normal / low
	Reason    string `json:"reason,omitempty"`
}

type TopicOpenedPayload struct {
	TopicID   string `json:"topic_id"`
	ProjectID string `json:"project_id"`
	ThreadID  string `json:"thread_id"` // the discussion thread
	Title     string `json:"title"`
	Kind      string `json:"kind,omitempty"`
	Origin    string `json:"origin"` // triage / lead / user
}

// RejectedIdea is an idea the discussion turned down, with why.
type RejectedIdea struct {
	Idea   string `json:"idea"`
	Reason string `json:"reason"`
}

// Board is a project topic's board card.
type Board struct {
	Conclusion    string         `json:"conclusion"`
	OpenQuestions []string       `json:"open_questions"`
	Rejected      []RejectedIdea `json:"rejected"`
}

type TopicBoardPayload struct {
	TopicID string  `json:"topic_id"`
	Title   *string `json:"title,omitempty"`
	Board   *Board  `json:"board,omitempty"`
}

type TopicLinkPayload struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"` // related / duplicate / depends / derived
}

type TopicMergedPayload struct {
	From string `json:"from"`
	Into string `json:"into"`
}

type TopicClosedPayload struct {
	TopicID string `json:"topic_id"`
	// Reason: resolved / rejected / no_conclusion / shelved / merged / direct.
	Reason  string `json:"reason"`
	Summary string `json:"summary,omitempty"`
}

// PlanTask is one task a plan splits into; DependsOn are indexes of
// earlier tasks of the same plan.
type PlanTask struct {
	Kind       string `json:"kind"`
	Title      string `json:"title"`
	Goal       string `json:"goal"`
	Acceptance string `json:"acceptance"`
	DependsOn  []int  `json:"depends_on,omitempty"`
}

// PlanBody holds a plan's fixed sections.
type PlanBody struct {
	Problem    string     `json:"problem"`
	Approach   string     `json:"approach"`
	OutOfScope string     `json:"out_of_scope"`
	Acceptance []string   `json:"acceptance"`
	Risks      string     `json:"risks"`
	Tasks      []PlanTask `json:"tasks"`
	Delivery   string     `json:"delivery"` // branch / merge / pr
}

type PlanPayload struct {
	PlanID        string   `json:"plan_id"`
	ProjectID     string   `json:"project_id"`
	TopicID       string   `json:"topic_id"`
	TopicIDs      []string `json:"topic_ids,omitempty"`
	PreviousID    string   `json:"previous_id,omitempty"`
	PredecessorID string   `json:"predecessor_id,omitempty"`
	Version       int      `json:"version"`
	Title         string   `json:"title"`
	Body          PlanBody `json:"body"`
	Note          string   `json:"note,omitempty"`
}

type PlanActionPayload struct {
	PlanID string `json:"plan_id"`
	// Via is where the user approved: plan_page or main_chat (the card).
	Via        string   `json:"via,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	CloseTopic bool     `json:"close_topic,omitempty"`
	TaskIDs    []string `json:"task_ids,omitempty"`
}

type PlanCommentPayload struct {
	PlanID    string `json:"plan_id"`
	CommentID string `json:"comment_id"`
	Section   string `json:"section"`
	Index     int    `json:"index"`
	Text      string `json:"text"`
}
