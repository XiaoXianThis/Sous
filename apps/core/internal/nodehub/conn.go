package nodehub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/XiaoXianThis/Sous/apps/core/internal/auth"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/proto"
	"github.com/XiaoXianThis/Sous/apps/core/internal/redact"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/sysmap"
)

const (
	helloTimeout = 10 * time.Second
	pingEvery    = 20 * time.Second
	writeTimeout = 10 * time.Second
	maxFrame     = 4 << 20
)

type nodeConn struct {
	hub    *Hub
	nodeID string
	ws     *websocket.Conn
	out    chan proto.Frame
	ctx    context.Context
	cancel context.CancelFunc

	// From hello: whether the node answers node.request, and whether its
	// node.json allows it.
	canAdmin bool
	adminOn  bool
	// addrs are the machine's own addresses and where it connects from:
	// hints for peerNote.
	addrs []string

	mu         sync.Mutex
	dispatched map[string]bool
	refs       map[string]runRef                  // run id -> where its events go
	pending    map[string]chan proto.NodeResponse // node.request id -> its caller
}

// runRef is the thread and task a run's events belong to.
type runRef struct{ thread, task string }

// stamp sets the run, thread and task of an event.
func (r runRef) stamp(ev event.Event, runID string) event.Event {
	ev.ThreadID, ev.TaskID, ev.RunID = r.thread, r.task, runID
	return ev
}

// ServeNode handles GET /node: a daemon's connection, authenticated by its
// device token in the Authorization header.
func (h *Hub) ServeNode(w http.ResponseWriter, r *http.Request) {
	var node store.Node
	var err error
	if t, ok := auth.TunnelOf(r.Context()); ok && t.Device != "" {
		// The brain's link from a machine it verified through the relay.
		node, err = h.log.Store.Node(r.Context(), t.Device)
		if err != nil || node.Revoked {
			http.Error(w, "unknown machine", http.StatusUnauthorized)
			return
		}
	} else {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" {
			http.Error(w, "missing device token", http.StatusUnauthorized)
			return
		}
		node, err = h.log.Store.NodeByToken(r.Context(), hashToken(token))
		if err != nil {
			http.Error(w, "unknown or revoked device token", http.StatusUnauthorized)
			return
		}
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(maxFrame)
	ctx, cancel := context.WithCancel(context.Background())
	c := &nodeConn{hub: h, nodeID: node.ID, ws: ws, out: make(chan proto.Frame, sendBuffer), ctx: ctx, cancel: cancel,
		dispatched: map[string]bool{}, refs: map[string]runRef{}, pending: map[string]chan proto.NodeResponse{}}
	defer cancel()
	defer ws.CloseNow()

	helloCtx, done := context.WithTimeout(ctx, helloTimeout)
	var hello proto.Hello
	f, err := c.read(helloCtx)
	done()
	if err != nil || f.T != proto.THello || f.Decode(&hello) != nil {
		ws.Close(websocket.StatusPolicyViolation, "expected hello")
		return
	}
	for _, cp := range hello.Caps {
		c.canAdmin = c.canAdmin || cp == proto.CapAdmin
	}
	c.adminOn = c.canAdmin && hello.Admin
	c.addrs = append(hello.Addrs, remoteIP(r))

	h.mu.Lock()
	if old := h.conns[node.ID]; old != nil {
		old.close("replaced by a new connection")
	}
	h.conns[node.ID] = c
	h.mu.Unlock()
	slog.Info("nodehub: machine connected", "node", node.ID, "name", node.Name, "version", hello.Version)

	go c.writer()
	h.log.Append(ctx, event.New(event.NodeOnline, event.ActorSystem, "", event.NodePayload{
		NodeID: node.ID, OS: hello.OS, Arch: hello.Arch, Hostname: hello.Hostname, Version: hello.Version,
	}))
	c.welcome(ctx)
	h.dispatchQueued(ctx, node.ID)

	for {
		f, err := c.read(ctx)
		if err != nil {
			break
		}
		if err := c.handle(ctx, f); err != nil {
			slog.Warn("nodehub: frame failed", "node", node.ID, "type", f.T, "err", err)
			continue // no ack: the node resends it
		}
		if f.Seq > 0 {
			c.send(proto.New(proto.TAck, proto.Ack{Seq: f.Seq}))
		}
	}

	h.mu.Lock()
	current := h.conns[node.ID] == c
	if current {
		delete(h.conns, node.ID)
	}
	h.mu.Unlock()
	if current {
		h.log.Append(context.Background(), event.New(event.NodeOffline, event.ActorSystem, "", event.NodePayload{NodeID: node.ID}))
		slog.Info("nodehub: machine disconnected", "node", node.ID)
	}
}

func (c *nodeConn) read(ctx context.Context) (proto.Frame, error) {
	var f proto.Frame
	typ, raw, err := c.ws.Read(ctx)
	if err != nil {
		return f, err
	}
	if typ != websocket.MessageText {
		return f, errors.New("binary frame")
	}
	return f, json.Unmarshal(raw, &f)
}

func (c *nodeConn) writer() {
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case f := <-c.out:
			raw, _ := json.Marshal(f)
			wctx, cancel := context.WithTimeout(c.ctx, writeTimeout)
			err := c.ws.Write(wctx, websocket.MessageText, raw)
			cancel()
			if err != nil {
				c.cancel()
				return
			}
		case <-ping.C:
			pctx, cancel := context.WithTimeout(c.ctx, writeTimeout)
			err := c.ws.Ping(pctx)
			cancel()
			if err != nil {
				c.cancel()
				return
			}
		}
	}
}

func (c *nodeConn) send(f proto.Frame) {
	c.mapFrame("nodehub>machine:"+c.nodeID, f)
	select {
	case c.out <- f:
	case <-c.ctx.Done():
	}
}

func (c *nodeConn) close(reason string) {
	c.ws.Close(websocket.StatusNormalClosure, reason)
	c.cancel()
}

// welcome tells the node which runs the Hub thinks it is running, and
// repeats decisions on their approvals in case the node missed them.
func (c *nodeConn) welcome(ctx context.Context) {
	st := c.hub.log.Store
	running, err := st.Runs(ctx, store.RunFilter{NodeID: c.nodeID, Statuses: []string{event.RunStatusRunning}})
	if err != nil {
		slog.Error("nodehub: list running runs", "err", err)
	}
	resume := []string{}
	for _, r := range running {
		resume = append(resume, r.ID)
		c.mu.Lock()
		c.dispatched[r.ID] = true
		c.refs[r.ID] = runRef{r.ThreadID, r.TaskID}
		c.mu.Unlock()
	}
	c.send(proto.New(proto.TWelcome, proto.Welcome{NodeID: c.nodeID, ResumeRuns: resume}))
	for _, r := range running {
		decided, _ := st.Approvals(ctx, "decided", r.ID)
		for _, a := range decided {
			c.send(proto.New(proto.TApprovalDecide, proto.ApprovalDecide{ApprovalID: a.ID, RunID: r.ID, OptionID: a.OptionID}))
		}
		// Follow-ups the agent has not read yet; the node drops the ones it
		// already holds.
		for _, m := range c.hub.Undelivered(ctx, r.ID) {
			c.send(proto.New(proto.TRunMessage, proto.RunMessage{RunID: r.ID, Text: m.Text, MessageID: m.ID}))
		}
		if r.Paused {
			c.send(proto.New(proto.TRunPause, proto.RunPause{RunID: r.ID, Reason: r.PauseReason}))
		}
	}
}

func (c *nodeConn) dispatch(r store.Run) {
	c.mu.Lock()
	if c.dispatched[r.ID] {
		c.mu.Unlock()
		return
	}
	c.dispatched[r.ID] = true
	c.refs[r.ID] = runRef{r.ThreadID, r.TaskID}
	c.mu.Unlock()
	c.send(proto.New(proto.TRunStart, proto.RunStart{
		RunID: r.ID, Agent: r.Agent, Kind: r.Kind, RepoPath: r.RepoPath, Prompt: r.Prompt, PermissionMode: r.Mode,
		TaskID: r.TaskID, Purpose: r.Purpose, Branch: r.Branch, BaseBranch: r.BaseBranch, Title: r.Title, Force: r.Force,
		RecoveryNote: r.RecoveryNote, Options: r.Options, Persona: r.Persona, Setup: r.Setup,
		BaseFrom: r.BaseFrom, Git: r.Git, ResumeSession: r.ResumeSession, ContinuePrompt: r.ContinuePrompt,
	}))
}

// refOf returns the thread and task a run belongs to.
func (c *nodeConn) refOf(ctx context.Context, runID string) (runRef, error) {
	c.mu.Lock()
	ref, ok := c.refs[runID]
	c.mu.Unlock()
	if ok {
		return ref, nil
	}
	r, err := c.hub.log.Store.Run(ctx, runID)
	if err != nil {
		return runRef{}, err
	}
	if r.NodeID != c.nodeID {
		return runRef{}, fmt.Errorf("run %s belongs to another machine", runID)
	}
	ref = runRef{r.ThreadID, r.TaskID}
	c.mu.Lock()
	c.refs[runID] = ref
	c.mu.Unlock()
	return ref, nil
}

// store appends an event whose id is the frame id, so a resent frame is
// stored once.
func (c *nodeConn) store(ctx context.Context, f proto.Frame, ev event.Event) error {
	ev.ID = f.ID
	err := c.hub.appendApprovalEvent(ctx, ev)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: events.id") {
		return nil
	}
	return err
}

func (c *nodeConn) handle(ctx context.Context, f proto.Frame) error {
	c.mapFrame("machine:"+c.nodeID+">nodehub", f)
	switch f.T {
	case proto.TInventory:
		var inv proto.Inventory
		if err := f.Decode(&inv); err != nil {
			return err
		}
		agents, _ := json.Marshal(inv.Agents)
		p := event.NodePayload{NodeID: c.nodeID, Agents: agents, Concurrency: inv.Concurrency, Role: inv.Role, Workspaces: inv.Workspaces}
		if inv.Role != "" { // an M5 node: it reports wok too, even when missing
			wok := inv.Wok
			p.Wok = &wok
			if p.Workspaces == nil {
				p.Workspaces = []string{}
			}
		}
		return c.store(ctx, f, event.New(event.NodeInventory, event.ActorSystem, "", p))

	case proto.TNodeRepos:
		var nr proto.NodeRepos
		if err := f.Decode(&nr); err != nil {
			return err
		}
		return c.store(ctx, f, event.New(event.NodeRepos, event.ActorSystem, "", event.NodeReposPayload{NodeID: c.nodeID, NodeRepos: nr}))

	case proto.TRunStarted:
		var p proto.RunStarted
		if err := f.Decode(&p); err != nil {
			return err
		}
		ref, err := c.refOf(ctx, p.RunID)
		if err != nil {
			return err
		}
		ev := event.New(event.RunStarted, event.ActorSystem, "", event.RunStartedPayload{Workdir: p.Workdir, Branch: p.Branch, BaseBranch: p.BaseBranch,
			BaseCommit: p.BaseCommit})
		return c.store(ctx, f, ref.stamp(ev, p.RunID))

	case proto.TRunUpdate, proto.TRunOutput:
		var p proto.RunUpdate
		if err := f.Decode(&p); err != nil {
			return err
		}
		ref, err := c.refOf(ctx, p.RunID)
		if err != nil {
			return err
		}
		plan, _ := json.Marshal(p.Plan)
		payload := event.RunUpdatePayload{Kind: p.Kind, Text: p.Text, ToolCallID: p.ToolCallID, Title: p.Title, Status: p.Status, ToolKind: p.ToolKind, Category: p.Category}
		if p.Kind == proto.UpdatePermission {
			payload.Decision = p.Status
		}
		if len(p.Plan) > 0 {
			payload.Plan = plan
		}
		c.appendLog(p)
		if p.Kind == proto.UpdateStuck {
			go c.hub.stuck(context.WithoutCancel(ctx), ref, p.RunID, p.Text)
			return nil
		}
		if f.T == proto.TRunOutput {
			c.hub.log.Emit(ref.stamp(event.New(event.RunOutput, event.ActorSystem, "", payload), p.RunID))
			return nil
		}
		return c.store(ctx, f, ref.stamp(event.New(event.RunUpdate, event.ActorSystem, "", payload), p.RunID))

	case proto.TRunDiff:
		var p proto.RunDiff
		if err := f.Decode(&p); err != nil {
			return err
		}
		if _, err := c.refOf(ctx, p.RunID); err != nil {
			return err
		}
		return c.writeDiff(p)

	case proto.TRunEnded:
		var p proto.RunEnded
		if err := f.Decode(&p); err != nil {
			return err
		}
		ref, err := c.refOf(ctx, p.RunID)
		if err != nil {
			return err
		}
		if r, err := c.hub.log.Store.Run(ctx, p.RunID); err == nil && isFinal(r.Status) {
			return nil // already ended, for example cancelled while the node was away
		}
		ev := event.New(event.RunEnded, event.ActorSystem, "", event.RunEndedPayload{
			Status: p.Status, StopReason: p.StopReason, Summary: p.Summary, DiffStat: p.DiffStat, Error: p.Error,
			PRURL: p.PRURL, Conflict: p.Conflict, Git: p.Git, SessionID: p.SessionID,
			Outcome: p.Outcome, ErrorKind: p.ErrorKind, Refused: p.Refused,
		})
		return c.store(ctx, f, ref.stamp(ev, p.RunID))

	case proto.TRunTurn:
		var p proto.RunTurn
		if err := f.Decode(&p); err != nil {
			return err
		}
		ref, err := c.refOf(ctx, p.RunID)
		if err != nil {
			return err
		}
		ev := event.New(event.RunTurn, event.ActorSystem, "", event.RunTurnPayload{Text: p.Text, SessionID: p.SessionID})
		return c.store(ctx, f, ref.stamp(ev, p.RunID))

	case proto.TRunDelivered:
		var p proto.RunDelivered
		if err := f.Decode(&p); err != nil {
			return err
		}
		ref, err := c.refOf(ctx, p.RunID)
		if err != nil {
			return err
		}
		ev := event.New(event.RunMessageDelivered, event.ActorSystem, "", event.RunDeliveredPayload{MessageIDs: p.MessageIDs})
		return c.store(ctx, f, ref.stamp(ev, p.RunID))

	case proto.TNodeResponse:
		var p proto.NodeResponse
		if err := f.Decode(&p); err != nil {
			return err
		}
		c.mu.Lock()
		ch := c.pending[p.ReqID]
		delete(c.pending, p.ReqID)
		c.mu.Unlock()
		if ch != nil {
			ch <- p
		}
		return nil

	case proto.TNodeStream:
		var p proto.NodeStream
		if err := f.Decode(&p); err != nil {
			return err
		}
		c.hub.log.Emit(event.New(event.AgentJobOutput, event.ActorSystem, "", event.AgentJobPayload{
			NodeID: c.nodeID, JobID: p.JobID, Offset: p.Offset, Data: p.Data}))
		return nil

	case proto.TJobEnded:
		var p proto.JobEnded
		if err := f.Decode(&p); err != nil {
			return err
		}
		return c.store(ctx, f, event.New(event.AgentJobEnded, event.ActorSystem, "", event.AgentJobPayload{
			NodeID: c.nodeID, JobID: p.JobID, Kind: p.Kind, Agent: p.Agent, ExitCode: p.ExitCode, Error: p.Error}))

	case proto.TNodeUpdateResult:
		var p proto.NodeUpdateResult
		if err := f.Decode(&p); err != nil {
			return err
		}
		return c.updateResult(ctx, f, p)

	case proto.TRunAsk:
		var p proto.RunAsk
		if err := f.Decode(&p); err != nil {
			return err
		}
		ref, err := c.refOf(ctx, p.RunID)
		if err != nil {
			return err
		}
		return c.store(ctx, f, c.hub.askTrigger(ctx, ref, p))

	case proto.TApprovalRequest:
		var p proto.ApprovalRequest
		if err := f.Decode(&p); err != nil {
			return err
		}
		ref, err := c.refOf(ctx, p.RunID)
		if err != nil {
			return err
		}
		if len(f.Body) > 192<<10 {
			return fmt.Errorf("approval evidence exceeds limit")
		}
		p.Title = redact.Mask(p.Title)
		p.Detail = redact.Mask(p.Detail)
		if p.Evidence != nil {
			for i := range p.Evidence.Scripts {
				s := &p.Evidence.Scripts[i]
				s.Content = redact.Mask(s.Content)
				s.Path = redact.Mask(s.Path)
				s.Failure = redact.Mask(s.Failure)
			}
		}
		opts := make([]event.ApprovalOption, len(p.Options))
		for i, o := range p.Options {
			opts[i] = event.ApprovalOption{OptionID: o.OptionID, Name: o.Name, Kind: o.Kind}
		}
		detail := p.Detail
		if note := c.hub.peerNote(ctx, c.nodeID, p.Title+"\n"+p.Detail); note != "" {
			detail = strings.TrimSpace(detail + "\n\n" + note)
		}
		ev := event.New(event.ApprovalRequested, event.ActorSystem, "", event.ApprovalRequestedPayload{
			ApprovalID: p.ApprovalID, Title: p.Title, ToolKind: p.ToolKind, Detail: detail, Options: opts,
			Category: p.Category, Review: p.Review, Facts: p.Facts, Evidence: p.Evidence,
		})
		return c.store(ctx, f, ref.stamp(ev, p.RunID))
	}
	return nil // unknown frames from newer daemons are ignored
}

func isFinal(status string) bool {
	switch status {
	case event.RunStatusSucceeded, event.RunStatusFailed, event.RunStatusCancelled, event.RunStatusInterrupted:
		return true
	}
	return false
}

// appendLog keeps a readable transcript of the run in runs/<id>.log.
func (c *nodeConn) appendLog(p proto.RunUpdate) {
	var line string
	switch p.Kind {
	case proto.UpdateText:
		line = p.Text
	case proto.UpdateThought:
		return
	case proto.UpdateTool:
		line = fmt.Sprintf("\n[%s] %s %s\n", p.Status, p.ToolKind, p.Title)
		if p.Output != "" {
			line += indent(p.Output) + "\n"
		}
	case proto.UpdatePlan:
		var b strings.Builder
		b.WriteString("\n[plan]\n")
		for _, e := range p.Plan {
			fmt.Fprintf(&b, "  - [%s] %s\n", e.Status, e.Content)
		}
		line = b.String()
	case proto.UpdateStatus:
		line = "\n[sous] " + p.Text + "\n"
	case proto.UpdateStuck:
		line = "\n[sous] 卡住了：" + p.Text + "\n"
	case proto.UpdatePermission:
		line = fmt.Sprintf("\n[sous] 权限：%s（%s）%s\n", map[string]string{"allow": "自动放行", "deny": "拒绝"}[p.Status], p.Category, p.Title)
	}
	f, err := os.OpenFile(c.hub.LogPath(p.RunID), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		slog.Error("nodehub: open run log", "err", err)
		return
	}
	defer f.Close()
	f.WriteString(line)
}

func (c *nodeConn) writeDiff(p proto.RunDiff) error {
	flag := os.O_CREATE | os.O_WRONLY
	if p.Offset == 0 {
		flag |= os.O_TRUNC
	}
	f, err := os.OpenFile(c.hub.DiffPath(p.RunID), flag, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteAt([]byte(p.Chunk), p.Offset)
	return err
}

func parseAgents(raw json.RawMessage) []proto.AgentInfo {
	var out []proto.AgentInfo
	json.Unmarshal(raw, &out)
	return out
}

// updateResult records how a machine's update went and tells the user in
// the main thread: the machine restarts right after a success.
func (c *nodeConn) updateResult(ctx context.Context, f proto.Frame, p proto.NodeUpdateResult) error {
	if err := c.store(ctx, f, event.New(event.NodeUpdateResult, event.ActorSystem, "", event.NodeUpdatePayload{NodeID: c.nodeID, Version: p.Version, Error: p.Error})); err != nil {
		return err
	}
	n, _ := c.hub.log.Store.Node(ctx, c.nodeID)
	text := fmt.Sprintf("机器「%s」已经安装 %s，正在重启 sous。", n.Name, p.Version)
	if p.Error != "" {
		text = fmt.Sprintf("机器「%s」更新失败：%s", n.Name, p.Error)
	}
	main, err := c.hub.log.Store.MainThreadID(ctx)
	if err != nil {
		return nil
	}
	ev := event.New(event.MessageAssistant, event.ActorSystem, main, event.MessagePayload{MessageID: f.ID + "-msg", Content: text, Kind: event.KindNotice})
	ev.ID = f.ID + "-notice" // resent frames post it once
	if _, err := c.hub.log.Append(ctx, ev); err != nil && !strings.Contains(err.Error(), "UNIQUE") {
		return err
	}
	return nil
}

// indent prefixes every line of a tool's output, so it reads as part of the
// tool call above it in the run's log.
func indent(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "    " + l
	}
	return strings.Join(lines, "\n")
}

func (c *nodeConn) mapFrame(edge string, f proto.Frame) {
	var data struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal(f.Body, &data)
	refs := sysmap.Refs{RunID: data.RunID}
	if data.RunID != "" {
		// The run's task and thread, so the system page puts the frame with
		// the rest of its task: from the cache, else the store (and cached).
		c.mu.Lock()
		ref, ok := c.refs[data.RunID]
		c.mu.Unlock()
		if !ok {
			if r, err := c.hub.log.Store.Run(context.Background(), data.RunID); err == nil {
				ref, ok = runRef{r.ThreadID, r.TaskID}, true
				c.mu.Lock()
				c.refs[data.RunID] = ref
				c.mu.Unlock()
			}
		}
		if ok {
			refs.ThreadID, refs.TaskID = ref.thread, ref.task
		}
	}
	sysmap.Count(edge, refs, f.T)
}
