package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const agentSummaryBatchLimit = 32

// AgentSummaryFact contains a structured observation, not a raw transcript.
// Reports are self-reported; results, phases, and blockers are server facts.
// Ask events carry no prose; the batch supplies the current open ask anchors.
type AgentSummaryFact struct {
	AgentID, ConversationID, ProjectID, TaskID string
	Seq                                        int64
	Kind                                       string // report, verified, phase, blocked, ask
	Text                                       string
}

type AgentSummaryBatch struct {
	Facts      []AgentSummaryFact
	OpenAskIDs []string // bounded actual open asks for this agent at ThroughSeq
	AskCount   int
}

// AgentSummarySource must read the oldest next page in ascending seq order,
// from the actual thread/task/ask projections. Do not follow quotes, alias
// roots, CCs, references, or legacy parts. Include ask transitions as facts
// even when they don't add text, and read the ask snapshot at the page end.
type AgentSummarySource interface {
	AgentSummaryFacts(context.Context, store.AgentRef, int64, int) (AgentSummaryBatch, error)
}

// AgentSummaryBudget uses the actual compactor's model-source pool at the
// lowest, background-summary priority. It never takes a machine slot, waits
// for capacity, or switches pools. Return false, nil without calling run if
// the pool is full, cooling down, or needed by foreground work. On admission,
// hold the pool lease for one synchronous run and propagate its error.
type AgentSummaryBudget interface {
	TryAgentSummary(ctx context.Context, agent store.AgentRef, run func(context.Context) error) (started bool, err error)
}

type agentSummaryRefine func(context.Context, string, []agentSummaryNote) (summary string, started bool, err error)

type agentSummaryJournal interface {
	LatestAgentSummary(context.Context, string) (store.AgentSummary, error)
	PutAgentSummary(context.Context, store.AgentSummary, int64) error
}

type agentSummaryStore struct{ log *eventlog.Log }

func (s agentSummaryStore) LatestAgentSummary(ctx context.Context, id string) (store.AgentSummary, error) {
	return s.log.Store.LatestAgentSummary(ctx, id)
}

func (s agentSummaryStore) PutAgentSummary(ctx context.Context, summary store.AgentSummary, version int64) error {
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		return w.PutAgentSummary(summary, version)
	})
	return err
}

type agentSummaryNote struct {
	Seq  int64  `json:"seq"`
	Text string `json:"text"`
}

type agentSummaryData struct {
	AgentID  string             `json:"agent_id"`
	TaskID   string             `json:"task_id"`
	Project  string             `json:"project_id"`
	BotID    string             `json:"bot_id"`
	Progress []agentSummaryNote `json:"progress,omitempty"`
	Verified []agentSummaryNote `json:"verified,omitempty"`
	Phase    *agentSummaryNote  `json:"phase,omitempty"`
	Blocked  *agentSummaryNote  `json:"blocked,omitempty"`
	Asks     []string           `json:"asks,omitempty"`
	AskCount int                `json:"ask_count,omitempty"`
}

func summaryData(ref store.AgentRef, row store.AgentSummary) (agentSummaryData, error) {
	if row == (store.AgentSummary{}) {
		return agentSummaryData{AgentID: ref.ID, TaskID: ref.TaskID, Project: ref.ProjectID, BotID: ref.BotID}, nil
	}
	var d agentSummaryData
	if row.ConversationID != ref.ConversationID || row.ThroughSeq <= 0 || row.Version <= 0 ||
		json.Unmarshal([]byte(row.Structured), &d) != nil ||
		d.AgentID != ref.ID || d.TaskID != ref.TaskID || d.Project != ref.ProjectID || d.BotID != ref.BotID {
		return agentSummaryData{}, store.ErrBotConflict
	}
	return d, nil
}

// RefreshAgentSummary is a background, one-page operation for committed P3
// agent conversations. Call it outside dispatch and bot turn workers. More
// means to revisit on a later refresh tick: either the page was full or the
// pool declined refinement. Don't wait or spin for a pool slot. It never
// changes a thread segment, a receipt or an authorization root.
func (s *Supervisor) RefreshAgentSummary(ctx context.Context, agentID string, source AgentSummarySource, budget AgentSummaryBudget) (more bool, err error) {
	st := s.opt.Log.Store
	if !st.BotAgentsEnabled() {
		return false, store.ErrBotAgentsDisabled
	}
	ref, err := st.Agent(ctx, agentID)
	if err != nil {
		return false, err
	}
	c, err := st.Conversation(ctx, ref.ConversationID)
	if err != nil {
		return false, err
	}
	bot, err := st.Bot(ctx, ref.BotID)
	if err != nil {
		return false, err
	}
	if c.Kind != "agent" || c.BotID != bot.ID || bot.ProjectID == "" || bot.ProjectID != ref.ProjectID || c.SubjectID != ref.TaskID {
		return false, store.ErrBotConflict
	}
	return refreshAgentSummary(ctx, agentSummaryStore{s.opt.Log}, ref, source, s.window(ctx), s.agentSummaryRefiner(c, ref, budget))
}

func (s *Supervisor) agentSummaryRefiner(c store.Conversation, ref store.AgentRef, budget AgentSummaryBudget) agentSummaryRefine {
	if s.opt.Compactor == nil {
		return nil
	}
	return func(ctx context.Context, old string, notes []agentSummaryNote) (string, bool, error) {
		if budget == nil {
			return "", false, errors.New("agent summary: no refinement budget")
		}
		var summary string
		started, err := budget.TryAgentSummary(ctx, ref, func(ctx context.Context) error {
			var err error
			summary, err = s.refineAgentSummary(ctx, c, old, notes)
			return err
		})
		if err == nil && started != (summary != "") {
			err = errors.New("agent summary: inconsistent refinement budget result")
		}
		return summary, started, err
	}
}

func refreshAgentSummary(ctx context.Context, journal agentSummaryJournal, ref store.AgentRef, source AgentSummarySource, window int,
	refine agentSummaryRefine) (bool, error) {
	old, err := journal.LatestAgentSummary(ctx, ref.ConversationID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	d, err := summaryData(ref, old)
	if err != nil {
		return false, err
	}
	batch, err := source.AgentSummaryFacts(ctx, ref, old.ThroughSeq, agentSummaryBatchLimit)
	if err != nil || len(batch.Facts) == 0 {
		return false, err
	}
	if len(batch.Facts) > agentSummaryBatchLimit || len(batch.OpenAskIDs) > 8 || batch.AskCount < len(batch.OpenAskIDs) {
		return false, store.ErrBotConflict
	}
	through := old.ThroughSeq
	for _, f := range batch.Facts {
		if f.Seq <= through || f.AgentID != ref.ID || f.ConversationID != ref.ConversationID || f.ProjectID != ref.ProjectID || f.TaskID != ref.TaskID || len(f.Text) > 16<<10 {
			return false, store.ErrBotConflict
		}
		through = f.Seq
		n := agentSummaryNote{Seq: f.Seq, Text: agentSummaryLine(f.Text, 240)}
		switch f.Kind {
		case "report":
			if n.Text != "" {
				d.Progress = append(d.Progress, n)
			}
		case "verified":
			d.Verified = append(d.Verified, n)
		case "phase":
			d.Phase = &n
			d.Blocked = nil
		case "blocked":
			d.Blocked = &n
		case "ask": // carries no question or answer text
		default:
			return false, store.ErrBotConflict
		}
	}
	d.Verified = d.Verified[max(0, len(d.Verified)-4):]
	d.Asks, d.AskCount = slices.Clone(batch.OpenAskIDs), batch.AskCount
	for n, id := range d.Asks {
		if id == "" || agentSummaryLine(id, 96) != id || slices.Contains(d.Asks[:n], id) {
			return false, store.ErrBotConflict
		}
	}

	text := old.Summary
	growth := 0
	for _, n := range d.Progress {
		growth += estimateText(n.Text) + 8
	}
	if len(d.Progress) > 6 || growth > max(64, int(SummaryBudgetRatio*float64(window))) {
		if refine != nil {
			var started bool
			text, started, err = refine(ctx, old.Summary, d.Progress)
			if err != nil {
				return false, err // leave old contents and watermark together
			}
			if !started {
				return true, nil // the next refresh rereads this exact interval
			}
			d.Progress = nil
		} else {
			d.Progress = d.Progress[max(0, len(d.Progress)-6):]
		}
	}
	structured, err := json.Marshal(d)
	if err != nil {
		return false, err
	}
	next := store.AgentSummary{ConversationID: ref.ConversationID, ThroughSeq: through, PreviousSeq: old.ThroughSeq,
		SourceHash: agentSummarySourceHash(old, batch), Structured: string(structured), Summary: text}
	if err := journal.PutAgentSummary(ctx, next, old.Version); err != nil {
		return false, err // A rejects both a stale CAS and a regressing watermark
	}
	return len(batch.Facts) == agentSummaryBatchLimit, nil
}

func agentSummarySourceHash(old store.AgentSummary, batch AgentSummaryBatch) string {
	wire, _ := json.Marshal(batch) // a bounded page with no unsupported JSON types
	return botHash(append([]byte(old.SourceHash+"\n"), wire...))
}

func agentSummaryLine(text string, limit int) string {
	return externalText(strings.Join(strings.Fields(text), " "), limit)
}

// Child deliveries aren't ordinary bot turns. Read their inbox metadata for
// the optional tail without claiming them or bringing their bodies into chat.
// On a partial runtime or read failure, the ordinary pending count still works.
func agentInboxGroups(ctx context.Context, st *store.Store, bot store.Bot, through int64) []botInboxGroup {
	rows, err := st.DB().QueryContext(ctx, `SELECT c.id,count(*),max(b.urgent),max(i.message_seq)
	 FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id
	 JOIN conversations c ON c.id=b.conversation_id
	 JOIN bot_agent_sessions a ON a.conversation_id=c.id AND a.task_id=c.subject_id AND a.bot_id=c.bot_id
	 WHERE i.recipient=? AND c.bot_id=? AND c.kind='agent' AND c.archived_at=0
	 AND b.sender='agent:' || a.id AND b.kind='report' AND i.copy=0 AND i.processed_at IS NULL
	 AND i.message_seq<=? AND json_extract(a.record,'$.ProjectID')=?
	 GROUP BY c.id ORDER BY max(b.urgent) DESC,max(i.message_seq) DESC,c.id LIMIT 20`, "bot:"+bot.ID, bot.ID, through, bot.ProjectID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var groups []botInboxGroup
	for rows.Next() {
		var g botInboxGroup
		if err := rows.Scan(&g.conversation, &g.n, &g.urgent, &g.latest); err != nil {
			return nil
		}
		groups = append(groups, g)
	}
	if rows.Err() != nil {
		return nil
	}
	return groups
}

// agentInboxDetail reads stored summary only. It never reads child messages
// and cannot change the caller's instructions or authorized input IDs.
func agentInboxDetail(ctx context.Context, p botchat.BotPerms, bot store.Bot, conversationID string, through int64,
	conversation func(context.Context, string) (store.Conversation, error), latest func(context.Context, string) (store.AgentSummary, error)) string {
	c, err := conversation(ctx, conversationID)
	if err != nil || c.ID != conversationID || c.Kind != "agent" || c.BotID != bot.ID || bot.ProjectID == "" || c.ArchivedAt != 0 ||
		!botchat.CanRead(p, botchat.ReadTarget{Kind: botchat.ReadConversation, BotID: c.BotID, ProjectID: bot.ProjectID, Visible: true}) {
		return ""
	}
	row, err := latest(ctx, c.ID)
	if err != nil || row.ThroughSeq <= 0 || row.ThroughSeq > through || row.Version > through {
		return ""
	}
	var d agentSummaryData
	if json.Unmarshal([]byte(row.Structured), &d) != nil || d.AgentID == "" || d.BotID != bot.ID || d.Project != bot.ProjectID || d.TaskID != c.SubjectID || row.ConversationID != c.ID {
		return ""
	}
	var items []string
	if d.Phase != nil {
		items = append(items, "阶段："+agentSummaryLine(d.Phase.Text, 35))
	}
	if len(d.Verified) > 0 {
		n := d.Verified[len(d.Verified)-1]
		items = append(items, fmt.Sprintf("已核验 [#%d]：%s", n.Seq, agentSummaryLine(n.Text, 75)))
	}
	if d.Blocked != nil {
		items = append(items, "受阻："+agentSummaryLine(d.Blocked.Text, 60))
	}
	if d.AskCount > 0 {
		items = append(items, fmt.Sprintf("待答 %d 条（%s）", d.AskCount, agentSummaryLine(strings.Join(d.Asks, "、"), 85)))
	}
	if n := len(d.Progress); n > 0 {
		items = append(items, "自述："+agentSummaryLine(d.Progress[n-1].Text, 100))
	} else if row.Summary != "" {
		items = append(items, "自述摘要："+agentSummaryLine(row.Summary, 100))
	}
	if len(items) == 0 {
		return ""
	}
	return fmt.Sprintf("截至 #%d · %s", row.ThroughSeq, strings.Join(items, "；"))
}
