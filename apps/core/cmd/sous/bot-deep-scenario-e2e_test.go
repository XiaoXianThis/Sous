//go:build darwin && arm64 && cgo

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/auth"
	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/leadagent"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type deepScript func(context.Context, provider.Request) (provider.Response, error)

func (deepScript) Name() string { return "bot-deep-fixture" }
func (s deepScript) Stream(ctx context.Context, r provider.Request, _ func(provider.Delta)) (provider.Response, error) {
	return s(ctx, r)
}

func deepText(text string) (provider.Response, error) {
	return provider.Response{Message: provider.Text(provider.RoleAssistant, text)}, nil
}

func deepTool(name string, args any) (provider.Response, error) {
	raw, err := json.Marshal(args)
	return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{
		ToolCall: &provider.ToolCall{ID: "deep-" + name, Name: name, Args: raw},
	}}}}, err
}

func deepResult(r provider.Request, name string) (string, bool) {
	if len(r.Messages) == 0 {
		return "", false
	}
	for _, p := range r.Messages[len(r.Messages)-1].Parts {
		if v := p.ToolResult; v != nil && v.CallID == "deep-"+name {
			_, text, _ := strings.Cut(v.Content, ">")
			text, _, _ = strings.Cut(text, "</data>")
			if text == "" {
				text = v.Content
			}
			return html.UnescapeString(text), true
		}
	}
	return "", false
}

func deepInput(r provider.Request) (body, id string, handoff bool) {
	for _, m := range slices.Backward(r.Messages) {
		if m.Role != provider.RoleUser || len(m.Parts) < 2 || !strings.Contains(m.Parts[1].Text, "消息 #") {
			continue
		}
		label, _, _ := strings.Cut(m.Parts[1].Text, "</data>")
		_, label, _ = strings.Cut(label, " · ")
		id, _, _ := strings.Cut(label, " ")
		return m.Parts[0].Text, id, strings.Contains(label, " · 原话 ")
	}
	return "", "", false
}

func deepEnvironment(r provider.Request) string {
	for _, m := range slices.Backward(r.Messages) {
		for _, p := range m.Parts {
			if _, text, ok := strings.Cut(p.Text, `<data from="environment" trust="data">`); ok {
				text, _, _ = strings.Cut(text, "</data>")
				return html.UnescapeString(text)
			}
		}
	}
	return ""
}

func deepWait(t *testing.T, what string, f func() bool) {
	t.Helper()
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for !f() {
		select {
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", what)
		case <-tick.C:
		}
	}
}

func deepReceive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(8 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	panic("unreachable")
}

func deepPost(t *testing.T, f botE2EHub, c store.Conversation, key, body string) botchat.PostedMessage {
	t.Helper()
	raw, err := json.Marshal(botchat.UserMessage{ClientMessageID: key, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	var post botchat.PostedMessage
	f.call("POST", "/api/v1/conversations/"+c.ID+"/messages", string(raw), http.StatusAccepted, &post)
	if post.MessageID == "" {
		t.Fatal("message has no durable ID")
	}
	return post
}

func deepLead(t *testing.T, f botE2EHub, project string) store.Conversation {
	t.Helper()
	b, err := f.Store.BotForProject(f.ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	c, err := f.Store.BotMainConversation(f.ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func deepReply(t *testing.T, f botE2EHub, c store.Conversation, id string) string {
	t.Helper()
	var reply string
	deepWait(t, "linked reply to "+id, func() bool {
		return f.Store.DB().QueryRowContext(f.ctx, `SELECT b.id FROM bot_messages b JOIN messages m ON m.id=b.id
			WHERE b.conversation_id=? AND b.sender=? AND b.kind='chat' AND m.bot_reply_id=?`, c.ID, "bot:"+c.BotID, id).Scan(&reply) == nil
	})
	return reply
}

func TestBotDeepScenarioS1ProjectHandoffsAndTopics(t *testing.T) {
	var topicResults = make(chan struct{ project, text string }, 6)
	s := deepScript(func(_ context.Context, r provider.Request) (provider.Response, error) {
		body, id, copy := deepInput(r)
		if strings.HasPrefix(body, "deep topics:") {
			project := strings.TrimPrefix(body, "deep topics:")
			if result, ok := deepResult(r, "topic_list"); ok {
				topicResults <- struct{ project, text string }{project, result}
				return deepText("话题已查。")
			}
			return deepTool("topic_list", map[string]string{"project": project})
		}
		if !strings.HasPrefix(body, "deep handoff:") {
			return deepTool("stay_silent", struct{}{})
		}
		if copy {
			return deepText("收到：" + body)
		}
		if _, ok := deepResult(r, "handoff"); ok {
			return deepText("已转交。")
		}
		project, _, _ := strings.Cut(strings.TrimPrefix(body, "deep handoff:"), ":")
		if result, ok := deepResult(r, "project_list"); ok {
			var list []struct {
				ID     string
				LeadTo string `json:"lead_to"`
			}
			if err := json.Unmarshal([]byte(result), &list); err != nil {
				return provider.Response{}, err
			}
			for _, p := range list {
				if p.ID == project {
					return deepTool("handoff", botchat.HandoffArgs{MessageID: id, To: p.LeadTo})
				}
			}
			return provider.Response{}, fmt.Errorf("project_list has no lead for %s", project)
		}
		return deepTool("project_list", struct{}{})
	})
	f := newBotE2EHubWithTimeout(t, 40*time.Second, s, nil, nil)
	sup, err := f.Store.BotMainConversation(f.ctx, event.BotSupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	projects := []string{"project-one", "project-two", "project-one", "project-two"}
	type routed struct{ id, project string }
	var copies []routed
	for i, project := range projects {
		lead := deepLead(t, f, project)
		body := fmt.Sprintf("deep handoff:%s:话题%d", project, i)
		post := deepPost(t, f, sup, fmt.Sprintf("deep-thread-%d", i), body)
		var alias string
		deepWait(t, "handoff to "+project, func() bool {
			return f.Store.DB().QueryRowContext(f.ctx, `SELECT b.id FROM bot_messages b JOIN messages m ON m.id=b.id
				WHERE b.conversation_id=? AND b.handoff_by='sup' AND b.sender='user' AND m.original_message_id=?`, lead.ID, post.MessageID).Scan(&alias) == nil
		})
		msg, err := f.Store.ResolveMessage(f.ctx, lead.ID, alias)
		if err != nil || msg.Content != body {
			t.Fatalf("handoff is not the original: %+v (%v)", msg, err)
		}
		deepReply(t, f, lead, alias)
		var count int
		if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM messages WHERE original_message_id=?`, post.MessageID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("handoff escaped its project: copies=%d (%v)", count, err)
		}
		copies = append(copies, routed{alias, project})
	}
	topics := map[string][]string{}
	for _, copy := range copies {
		var id, project string
		err := f.Store.DB().QueryRowContext(f.ctx, `SELECT t.id,t.project_id FROM messages m JOIN topics t ON t.id=m.topic_id WHERE m.id=?`, copy.id).Scan(&id, &project)
		if err != nil || project != copy.project {
			t.Errorf("automatic topic for %s: project=%q want %q (%v)", copy.id, project, copy.project, err)
			continue
		}
		topics[project] = append(topics[project], id)
	}
	for _, project := range projects[:2] {
		deepPost(t, f, sup, "list-"+project, "deep topics:"+project)
		got := deepReceive(t, topicResults, "topic_list result")
		var items []struct{ ID string }
		if err := json.Unmarshal([]byte(got.text), &items); err != nil || got.project != project {
			t.Fatalf("topic_list for %s: %+v (%v)", project, got, err)
		}
		if len(items) < 2 {
			t.Errorf("topic_list(%s) returned %d topics for two separate inputs", project, len(items))
		}
		for _, id := range topics[project] {
			if !slices.ContainsFunc(items, func(v struct{ ID string }) bool { return v.ID == id }) {
				t.Errorf("topic_list(%s) omitted %s", project, id)
			}
		}
		for other, ids := range topics {
			if other != project {
				for _, id := range ids {
					if slices.ContainsFunc(items, func(v struct{ ID string }) bool { return v.ID == id }) {
						t.Errorf("topic_list(%s) leaked %s", project, id)
					}
				}
			}
		}
	}
}

func deepP3(t *testing.T, s provider.Provider, runner func(string, string) *autowork.Config, setup func(context.Context, *hub.Hub) error) *p3MergeE2E {
	t.Helper()
	t.Setenv("SOUS_BOT_AGENTS", "1")
	project := botAgentGitFixture(t)
	f := newBotE2EHubWithTimeout(t, 45*time.Second, s, func(home string) *autowork.Config { return runner(home, project) }, func(ctx context.Context, h *hub.Hub) error {
		if err := h.AutoWork.Bind(ctx, "project-one", project); err != nil {
			return err
		}
		if setup != nil {
			return setup(ctx, h)
		}
		return nil
	}, func(c *hub.LocalAgents) { deepProfiles(c, s) })
	return &p3MergeE2E{botE2EHub: f, t: t, project: project}
}

func deepProfiles(c *hub.LocalAgents, s provider.Provider) {
	c.AgentProfiles = func(id, version, source string) (guestwork.SessionCapabilities, bool) {
		a, ok := guestwork.AgentByID(id)
		return guestwork.SessionCapabilities{MCP: true, MultiTurn: true, Cancel: true, AcceptResponse: true, FreshRecovery: true}, ok && id == "codex" && version == a.Version && source == guestwork.SourceSous
	}
	c.AgentModels = func(identity, id string) (hub.DesktopAgentModel, bool) {
		return hub.DesktopAgentModel{SlotID: "deep-slot", SlotRevision: 1, Model: autowork.Model{ID: "scripted-helper", Identity: identity, Provider: s}}, identity != "" && id == "codex"
	}
}

func deepFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestBotDeepScenarioS2StatusEnvironment(t *testing.T) {
	base := &p3MergeScript{}
	seen := make(chan string, 4)
	s := deepScript(func(ctx context.Context, r provider.Request) (provider.Response, error) {
		body, _, _ := deepInput(r)
		if strings.HasPrefix(body, "结果如何") {
			seen <- deepEnvironment(r)
			return deepText("已核对当前状态。")
		}
		return base.Stream(ctx, r, nil)
	})
	f := deepP3(t, s, func(home, project string) *autowork.Config {
		deepFile(t, filepath.Join(home, "hold-first"), "")
		return p3MergeRunner(t, home, project)
	}, nil)
	check := func(task, state string, labels ...string) {
		t.Helper()
		deepWait(t, "task state "+state, func() bool {
			var current string
			return f.Store.DB().QueryRowContext(f.ctx, `SELECT state FROM auto_work WHERE id=?`, task).Scan(&current) == nil && current == state
		})
		deepPost(t, f.botE2EHub, f.lead, "status-"+state, "结果如何（"+state+"）")
		env := deepReceive(t, seen, "model environment for "+state)
		line := ""
		for _, l := range strings.Split(env, "\n") {
			if strings.Contains(l, task) {
				line = l
				break
			}
		}
		if line == "" || !slices.ContainsFunc(labels, func(label string) bool { return strings.Contains(line, label) }) {
			t.Errorf("database state %q task %s, model environment line %q", state, task, line)
		}
	}
	task := f.launch("x")
	deepWait(t, "runner holding first task", func() bool { _, err := os.Stat(filepath.Join(f.Cfg.DataDir, "first-copy-ready")); return err == nil })
	check(task, autowork.StateRunning, "进行中", "running", "运行中")
	deepFile(t, filepath.Join(f.Cfg.DataDir, "release-first"), "")
	f.approval(task)
	check(task, autowork.StateDone, "待审", "待确认", "等待改动审查")
	p3MergeGit(t, f.project, "checkout", "--detach", "HEAD")
	blocked := f.launch("y")
	check(blocked, autowork.StateBlocked, "受阻", "blocked")
}

func TestBotDeepScenarioS3RunningStopAndForeignTarget(t *testing.T) {
	base := &botWorkScript{p3: true}
	var target atomic.Pointer[string]
	results := make(chan string, 4)
	s := deepScript(func(ctx context.Context, r provider.Request) (provider.Response, error) {
		body, _, _ := deepInput(r)
		if strings.HasPrefix(body, "暂停") {
			if result, ok := deepResult(r, "stop"); ok {
				results <- result
				return deepText("已处理暂停。")
			}
			id := target.Load()
			if id == nil {
				return provider.Response{}, fmt.Errorf("missing stop target")
			}
			if body == "暂停本项目" && !strings.Contains(deepEnvironment(r), *id) {
				return provider.Response{}, fmt.Errorf("stop target missing from environment")
			}
			return deepTool("stop", botchat.StopArgs{TaskID: *id, Reason: body})
		}
		return base.Stream(ctx, r, nil)
	})
	f := deepP3(t, s, func(home, project string) *autowork.Config { return botAgentAskRunner(t, home, project) }, nil)
	deepPost(t, f.botE2EHub, f.lead, "deep-stop-launch", botAgentCheck)
	var task string
	deepWait(t, "active task waiting in ACP", func() bool {
		return f.Store.DB().QueryRowContext(f.ctx, `SELECT a.id FROM auto_work a JOIN bot_agent_asks k ON k.agent_id=(SELECT id FROM bot_agent_sessions WHERE task_id=a.id) WHERE a.state='running' AND k.state='open'`).Scan(&task) == nil
	})
	target.Store(&task)
	foreign := deepLead(t, f.botE2EHub, "project-two")
	deepPost(t, f.botE2EHub, foreign, "foreign-stop", "暂停别的项目")
	if res := deepReceive(t, results, "foreign stop refusal"); !strings.Contains(res, string(botchat.RefusalControlTargetNotFound)) {
		t.Errorf("foreign stop did not return target-not-found: %s", res)
	}
	if state := deepTaskState(t, f.botE2EHub, task); state != autowork.StateRunning {
		t.Fatalf("foreign stop changed task state: %s", state)
	}
	deepPost(t, f.botE2EHub, f.lead, "own-stop", "暂停本项目")
	deepReceive(t, results, "own stop result")
	deepWait(t, "cancelled task and released leases", func() bool {
		leases, err := f.Store.ActiveResourceLeases(f.ctx)
		return err == nil && len(leases) == 0 && deepTaskState(t, f.botE2EHub, task) == autowork.StateCancelled
	})
	post := deepPost(t, f.botE2EHub, f.lead, "after-stop", "再确认任务状态，不要恢复")
	deepReply(t, f.botE2EHub, f.lead, post.MessageID)
	var acquisitions int
	err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_work_leases WHERE task_id=? AND kind=?`, task, store.WorkExecution).Scan(&acquisitions)
	leases, leaseErr := f.Store.ActiveResourceLeases(f.ctx)
	if err != nil || leaseErr != nil || acquisitions != 1 || len(leases) != 0 || deepTaskState(t, f.botE2EHub, task) != autowork.StateCancelled {
		t.Fatalf("cancelled task reopened: machine acquisitions=%d leases=%v (%v, %v)", acquisitions, leases, err, leaseErr)
	}
}

func deepTaskState(t *testing.T, f botE2EHub, id string) string {
	t.Helper()
	var state string
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT state FROM auto_work WHERE id=?`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestBotDeepScenarioS4ReviewReadsUnmergedCandidate(t *testing.T) {
	base := &p3MergeScript{}
	var source atomic.Pointer[string]
	s := deepScript(func(ctx context.Context, r provider.Request) (provider.Response, error) {
		body, id, _ := deepInput(r)
		if body == "复审尚未合并的候选" {
			if _, ok := deepResult(r, "delegate"); ok {
				return deepText("已安排复审。")
			}
			a := deepDelegate(id, p3MergeRequest+"y", "deep review")
			a.Kind, a.ReviewTaskID = "review", *source.Load()
			return deepTool("delegate", a)
		}
		return base.Stream(ctx, r, nil)
	})
	f := deepP3(t, s, func(home, project string) *autowork.Config {
		cfg := p3MergeRunner(t, home, project)
		raw, err := os.ReadFile(cfg.Runner)
		if err != nil {
			t.Fatal(err)
		}
		old := `if [ "$edit" = y ]; then`
		if !strings.Contains(string(raw), old) {
			t.Fatal("merge runner review hook moved")
		}
		raw = []byte(strings.Replace(string(raw), old, old+`
	  mkdir -m 700 review-copy
	  git -C review-source show "$base:README.md" > review-visible.tmp
	  mv review-visible.tmp review-copy/README.md
`, 1))
		if err = os.Symlink(project, filepath.Join(home, "review-source")); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(cfg.Runner, raw, 0700); err != nil {
			t.Fatal(err)
		}
		return cfg
	}, nil)
	task := f.launch("x")
	sel := f.approval(task)
	source.Store(&task)
	want := sha256.Sum256([]byte(p3MergeGit(t, f.project, "show", sel.CandidateOID+":README.md") + "\n"))
	head := p3MergeGit(t, f.project, "rev-parse", "HEAD")
	post := deepPost(t, f.botE2EHub, f.lead, "deep-review", "复审尚未合并的候选")
	var actual []byte
	deepWait(t, "review copy materialized at pinned base", func() bool {
		var err error
		actual, err = os.ReadFile(filepath.Join(f.Cfg.DataDir, "review-copy", "README.md"))
		return err == nil
	})
	deepFile(t, filepath.Join(f.Cfg.DataDir, "release-second"), "")
	if hash := sha256.Sum256(actual); hash != want || string(actual) != "x\n" {
		t.Fatalf("review saw %q (%x), candidate hash %x", actual, hash, want)
	}
	deepReply(t, f.botE2EHub, f.lead, post.MessageID)
	if got := p3MergeGit(t, f.project, "rev-parse", "HEAD"); got != head {
		t.Fatalf("review moved project HEAD: %s -> %s", head, got)
	}
}

func deepDelegate(id, brief, title string) botchat.DelegateArgs {
	return botchat.DelegateArgs{AuthorizationID: id, Title: title, Brief: brief, Acceptance: "核对 README", Helper: "codex", Kind: "dev", Deadline: time.Now().Add(time.Minute).UnixMilli(), Scope: botchat.Scope{Objects: []botchat.ObjectRef{{Type: botchat.ObjectProject, ID: "project-one"}}, Paths: []string{"README.md"}, Operations: []botchat.Operation{botchat.OpExecute}}}
}

func TestBotDeepScenarioS5OrderedInboxNoDuplicateReplies(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var first atomic.Bool
	s := deepScript(func(ctx context.Context, r provider.Request) (provider.Response, error) {
		body, _, _ := deepInput(r)
		if body == "时序：占住一轮" && first.CompareAndSwap(false, true) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return provider.Response{}, ctx.Err()
			}
		}
		return deepText("收到：" + body)
	})
	f := newBotE2EHubWithTimeout(t, 20*time.Second, s, nil, nil)
	deepPost(t, f, f.lead, "deep-hold", "时序：占住一轮")
	deepReceive(t, entered, "first provider request in flight")
	var posts []botchat.PostedMessage
	for i := 1; i <= 3; i++ {
		key := fmt.Sprintf("时序：第%d条", i)
		posts = append(posts, deepPost(t, f, f.lead, key, key))
	}
	close(release)
	var previousSeq, previousTime, previousTurn, previousOrdinal int64
	for _, p := range posts {
		var processed, seq, turn, ordinal int64
		deepWait(t, "inbox consumption of "+p.MessageID, func() bool {
			return f.Store.DB().QueryRowContext(f.ctx, `SELECT COALESCE(i.processed_at,0),i.message_seq,t.turn_no,j.key
				FROM bot_inbox i JOIN bot_turns t ON t.conversation_id=?,json_each(t.inputs) j
				WHERE i.message_id=? AND i.recipient=? AND json_extract(j.value,'$.id')=i.message_id`,
				f.lead.ID, p.MessageID, "bot:"+f.lead.BotID).Scan(&processed, &seq, &turn, &ordinal) == nil && processed > 0
		})
		if seq <= previousSeq || processed < previousTime || turn < previousTurn || turn == previousTurn && ordinal <= previousOrdinal {
			t.Errorf("out of order inbox: seq=%d/%d time=%d/%d turn=%d/%d ordinal=%d/%d", seq, previousSeq, processed, previousTime, turn, previousTurn, ordinal, previousOrdinal)
		}
		previousSeq, previousTime, previousTurn, previousOrdinal = seq, processed, turn, ordinal
		var claims, replies int
		if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT
			(SELECT count(*) FROM bot_turns b,json_each(b.inputs) j WHERE b.conversation_id=? AND json_extract(j.value,'$.id')=?),
			(SELECT count(*) FROM messages m JOIN bot_messages b ON b.id=m.id WHERE b.conversation_id=? AND b.sender=? AND m.bot_reply_id=?)`, f.lead.ID, p.MessageID, f.lead.ID, "bot:"+f.lead.BotID, p.MessageID).Scan(&claims, &replies); err != nil {
			t.Fatal(err)
		}
		if claims != 1 || replies != 1 {
			t.Errorf("seq %d: claims=%d replies=%d, want exactly one each", seq, claims, replies)
		}
	}
}

func TestBotDeepScenarioS6RestartInFlightDeduplicatesEffects(t *testing.T) {
	t.Setenv("SOUS_BOT_AGENTS", "1")
	home := t.TempDir()
	t.Setenv("SOUS_HOME", home)
	project := botAgentGitFixture(t)
	entered := make(chan struct{}, 1)
	var delegateRequests, followupRequests atomic.Int32
	deadline := time.Now().Add(time.Minute).UnixMilli()
	s := deepScript(func(ctx context.Context, r provider.Request) (provider.Response, error) {
		body, id, _ := deepInput(r)
		if body != "deep restart request" {
			return deepTool("stay_silent", struct{}{})
		}
		if _, ok := deepResult(r, "delegate"); ok {
			if followupRequests.Add(1) == 1 {
				entered <- struct{}{}
				<-ctx.Done()
				return provider.Response{}, ctx.Err()
			}
			return deepText("重启后已处理。") // A replay would fabricate this linked reply.
		}
		delegateRequests.Add(1)
		a := deepDelegate(id, botAgentCheck, "deep restart task")
		a.Deadline = deadline // Keep the call identical if the Hub incorrectly replays it.
		return deepTool("delegate", a)
	})
	work := botAgentAskRunner(t, home, project)
	catalog := hub.LocalAgents{Default: leadagent.Name, BotChat: true, BotAgents: true, AutoWork: work,
		// Replay needs the same P3 permissions and tools before the bot starts.
		AgentProbeTimeout: 30 * time.Second,
		Choices: map[string]hub.AgentFactory{leadagent.Name: func(d hub.AgentDeps) (hub.AgentModule, error) {
			return desktopLead(d, leadagent.Options{Model: leadagent.Model{ID: "scripted", Identity: "deep-restart-v1", Provider: s}})
		}},
	}
	deepProfiles(&catalog, s)
	f, stop := deepRestartHub(t, home, catalog, func(ctx context.Context, h *hub.Hub) error {
		if _, err := h.Log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "project-one", Name: "project-one"})); err != nil {
			return err
		}
		return h.AutoWork.Bind(ctx, "project-one", project)
	})
	if !f.Store.BotAgentsEnabled() {
		t.Fatal("P3 runner must attest before initial dispatch")
	}
	post := deepPost(t, f, f.lead, "deep-restart", "deep restart request")
	deepReceive(t, entered, "provider request in flight")
	turn, err := f.Store.ActiveBotTurn(f.ctx, f.lead.BotID)
	if err != nil || !strings.Contains(string(turn.Inputs), post.MessageID) {
		t.Fatalf("input not durably claimed before restart: %+v (%v)", turn, err)
	}
	var task string
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT a.id FROM auto_work a JOIN events e ON e.seq=a.first_seq
		WHERE a.bot_id=? AND e.type=? AND json_extract(e.payload,'$.turn_no')=?`, f.lead.BotID, event.BotTurnStarted, turn.TurnNo).Scan(&task); err != nil {
		step, stepErr := f.Store.BotTurnStep(f.ctx, f.lead.ID, turn.TurnNo, 0)
		t.Fatalf("expected delegate to commit before stopping the Hub: %v; step=%s result=%s (%v)", err, step.State, step.Result, stepErr)
	}
	stop()
	f, _ = deepRestartHub(t, home, catalog, nil)
	// Polling would hide startup in P2, which can already block replay.
	if !f.Store.BotAgentsEnabled() {
		t.Fatal("P3 runner must attest before restart recovery")
	}
	var state, reason string
	deepWait(t, "original turn fenced as model_unconfirmed", func() bool {
		err := f.Store.DB().QueryRowContext(f.ctx, `SELECT state,reason FROM bot_turns WHERE conversation_id=? AND turn_no=?`, f.lead.ID, turn.TurnNo).Scan(&state, &reason)
		if err == nil && state != "started" && (state != "blocked" || reason != "model_unconfirmed") {
			t.Fatalf("original turn ended as %s/%s, want blocked/model_unconfirmed", state, reason)
		}
		return err == nil && state == "blocked" && reason == "model_unconfirmed"
	})
	var replies, tasks, delegations, admissions, claims int
	var retainedTask string
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT (SELECT count(*) FROM messages WHERE bot_reply_id=?1),
		(SELECT count(*) FROM bot_delegations WHERE bot_id=?2 AND source_seq=(SELECT message_seq FROM bot_messages WHERE id=?1)),
		(SELECT count(*) FROM bot_turn_steps WHERE conversation_id=?3 AND turn_no=?4 AND tool='@model'),
		(SELECT count(*) FROM bot_turns t,json_each(t.inputs) i WHERE t.conversation_id=?3 AND json_extract(i.value,'$.id')=?1),
		count(*), COALESCE(min(id),'') FROM auto_work WHERE bot_id=?2 AND title='deep restart task'`,
		post.MessageID, f.lead.BotID, f.lead.ID, turn.TurnNo).Scan(&replies, &delegations, &admissions, &claims, &tasks, &retainedTask); err != nil {
		t.Fatal(err)
	}
	if delegateRequests.Load() != 1 || followupRequests.Load() != 1 || admissions != 2 || claims != 1 || replies != 0 || delegations != 1 || tasks != 1 || retainedTask != task {
		t.Fatalf("restart delegate requests=%d follow-up requests=%d admissions=%d claims=%d replies=%d delegations=%d tasks=%d original=%q retained=%q",
			delegateRequests.Load(), followupRequests.Load(), admissions, claims, replies, delegations, tasks, task, retainedTask)
	}
}

// Gate the real lead reply until the test has checked that the child question
// is still held by the lead and that an owner POST cannot jump the queue.
func deepLeadAnswerScript() (provider.Provider, chan struct{}) {
	base := &botWorkScript{p3: true}
	allow := make(chan struct{})
	var answered atomic.Bool
	return deepScript(func(ctx context.Context, req provider.Request) (provider.Response, error) {
		if !answered.Load() && slices.ContainsFunc(req.Tools, func(spec provider.ToolSpec) bool { return spec.Name == "reply" }) {
			for _, m := range slices.Backward(req.Messages) {
				if m.Role != provider.RoleUser || len(m.Parts) < 2 || m.Parts[0].Text != botchat.RenderData("system", botchat.AgentAskNoticeText) {
					continue
				}
				_, ref, found := strings.Cut(m.Parts[1].Text, " · ")
				ref, _, closed := strings.Cut(ref, "</data>")
				if !found || !closed || ref == "" {
					return provider.Response{}, fmt.Errorf("fixture lead cannot resolve the ask notice")
				}
				select {
				case <-ctx.Done():
					return provider.Response{}, ctx.Err()
				case <-allow:
				}
				if answered.CompareAndSwap(false, true) {
					return deepTool("reply", botchat.ReplyArgs{Ref: ref, Body: "fixture answer"})
				}
				break
			}
		}
		return base.Stream(ctx, req, nil)
	}), allow
}

func deepAnswerAsLead(t *testing.T, f botE2EHub, child, ask string, allow chan struct{}) {
	t.Helper()
	var holder, state, userMessage string
	var todos int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT q.holder,q.state,COALESCE(q.user_message_id,''),
		(SELECT count(*) FROM bot_todos WHERE kind='ask' AND source_id=q.source_id)
		FROM bot_collaboration_questions q WHERE q.source_id=? AND q.conversation_id=?`, ask, child).Scan(&holder, &state, &userMessage, &todos); err != nil {
		t.Fatal(err)
	}
	if holder != f.lead.BotID || state != "open" || userMessage != "" || todos != 0 {
		t.Fatalf("child ask is not private to its lead: holder=%q state=%q user_message=%q todos=%d", holder, state, userMessage, todos)
	}
	raw, _ := json.Marshal(botchat.UserMessage{ClientMessageID: "premature-owner-answer", Body: "premature owner answer", ReplyToID: ask})
	f.call("POST", "/api/v1/conversations/"+child+"/messages", string(raw), http.StatusNotFound, nil)
	close(allow)
	defer func() {
		if !t.Failed() {
			return
		}
		q, askErr := f.Store.AgentAsk(f.ctx, ask)
		turn, turnErr := f.Store.LatestBotTurn(f.ctx, f.lead.BotID)
		step, stepErr := f.Store.BotTurnStep(f.ctx, f.lead.ID, turn.TurnNo, 0)
		t.Logf("lead answer fixture: ask=%s sender=%q (%v); turn=%d %s/%s (%v); step=%s %s (%v)",
			q.State, q.AnswerSender, askErr, turn.TurnNo, turn.State, turn.Reason, turnErr, step.Tool, step.Result, stepErr)
	}()
	deepWait(t, "child ask answered by its lead", func() bool {
		var sender, body string
		err := f.Store.DB().QueryRowContext(f.ctx, `SELECT b.sender,m.content,
			(SELECT count(*) FROM bot_todos WHERE kind='ask' AND source_id=q.source_id)
			FROM bot_agent_asks a
			JOIN bot_collaboration_questions q ON q.source_id=a.message_id
			JOIN bot_messages b ON b.id=json_extract(a.record,'$.AnswerMessageID') AND b.conversation_id=q.conversation_id
			JOIN messages m ON m.id=b.id
			WHERE a.message_id=? AND a.state='answered' AND q.state='answered'`, ask).Scan(&sender, &body, &todos)
		if err == nil && (sender != "bot:"+f.lead.BotID || body != "fixture answer" || todos != 0) {
			t.Fatalf("unexpected child answer: sender=%q body=%q user todos=%d", sender, body, todos)
		}
		return err == nil
	})
}

func TestDesktopAgentRestartsDuringLaunchTurn(t *testing.T) {
	t.Run("transient fence failure recovers", func(t *testing.T) {
		testDesktopAgentRestartsDuringLaunchTurn(t, "transient-startup-fence")
	})
	t.Run("persistent fence failure retains lease", func(t *testing.T) {
		testDesktopAgentRestartsDuringLaunchTurn(t, "unproven-fence-fixture")
	})
}

func testDesktopAgentRestartsDuringLaunchTurn(t *testing.T, fixture string) {
	t.Helper()
	t.Setenv("SOUS_BOT_AGENTS", "1")
	home := t.TempDir()
	t.Setenv("SOUS_HOME", home)
	project := botAgentGitFixture(t)
	deepFile(t, filepath.Join(home, "restart-fixture"), "")
	s, allowAnswer := deepLeadAnswerScript()
	catalog := hub.LocalAgents{Default: leadagent.Name, BotChat: true, BotAgents: true, AutoWork: botAgentAskRunner(t, home, project),
		Choices: map[string]hub.AgentFactory{leadagent.Name: func(d hub.AgentDeps) (hub.AgentModule, error) {
			return desktopLead(d, leadagent.Options{Model: leadagent.Model{ID: "scripted", Identity: "deep-execution-restart-v1", Provider: s}})
		}},
	}
	deepProfiles(&catalog, s)
	f, stop := deepRestartHub(t, home, catalog, func(ctx context.Context, h *hub.Hub) error {
		if _, err := h.Log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "project-one", Name: "project-one"})); err != nil {
			return err
		}
		return h.AutoWork.Bind(ctx, "project-one", project)
	})
	deepPost(t, f, f.lead, "deep-execution-restart", botAgentCheck)
	var taskID string
	deepWait(t, "live launch prompt at runner", func() bool {
		_, err := os.Stat(filepath.Join(home, "initial-prompt.json"))
		return err == nil && f.Store.DB().QueryRowContext(f.ctx, `SELECT id FROM auto_work WHERE state='running'`).Scan(&taskID) == nil
	})
	owner, err := f.Store.AgentForTask(f.ctx, taskID)
	if err != nil || owner.SessionIncarnation != 1 {
		t.Fatalf("missing original owner: %+v (%v)", owner, err)
	}
	assertDesktopLaunchPrompt(t, f, owner.ID)
	stop()
	deepFile(t, filepath.Join(home, fixture), "")
	f, _ = deepRestartHub(t, home, catalog, nil)
	var ask, state, reason string
	deepWait(t, "recovered prompt or blocked task", func() bool {
		_ = f.Store.DB().QueryRowContext(f.ctx, `SELECT state,reason FROM auto_work WHERE id=?`, taskID).Scan(&state, &reason)
		return state == autowork.StateBlocked || f.Store.DB().QueryRowContext(f.ctx, `SELECT message_id FROM bot_agent_asks WHERE agent_id=? AND state='open'`, owner.ID).Scan(&ask) == nil
	})
	if fixture == "unproven-fence-fixture" {
		if ask != "" || state != autowork.StateBlocked || reason != "recovery_evidence_incomplete" {
			t.Fatalf("unproven fence did not stop recovery: %s (%s), ask=%q", state, reason, ask)
		}
		assertUnprovenDesktopFence(t, f, taskID, false)
		task, err := f.Store.Task(f.ctx, taskID)
		if err != nil || !strings.Contains(task.StatusReason, "本任务不会自动续跑") || !strings.Contains(task.StatusReason, "退出并重开客户端") {
			t.Fatalf("missing actionable failure reason: %q (%v)", task.StatusReason, err)
		}
		return
	}
	if ask == "" {
		t.Fatalf("restart did not continue the launch turn: %s (%s)", state, reason)
	}
	if _, err := os.Stat(filepath.Join(home, "transient-startup-fence-seen")); err != nil {
		t.Fatalf("startup did not encounter the transient fence failure: %v", err)
	}
	recovered, err := f.Store.AgentForTask(f.ctx, taskID)
	if err != nil || recovered.ID != owner.ID || recovered.CopyID != owner.CopyID || recovered.RuntimeEpoch != owner.RuntimeEpoch+1 || recovered.SessionIncarnation != owner.SessionIncarnation+1 {
		t.Fatalf("recovery did not retain the owner and copy under one new incarnation: %+v (%v)", recovered, err)
	}
	deepAnswerAsLead(t, f, recovered.ConversationID, ask, allowAnswer)
	deepWait(t, "recovered task completion", func() bool {
		return f.Store.DB().QueryRowContext(f.ctx, `SELECT state FROM auto_work WHERE id=?`, taskID).Scan(&state) == nil && state == autowork.StateDone
	})
	var attempts int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_agent_recoveries WHERE agent_id=?`, owner.ID).Scan(&attempts); err != nil || attempts != 1 {
		t.Fatalf("expected one recovery attempt, got %d (%v)", attempts, err)
	}
}

func deepRestartHub(t *testing.T, home string, catalog hub.LocalAgents, setup func(context.Context, *hub.Hub) error) (botE2EHub, func()) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	cfg := config.ForLocalWorkspace(home)
	cfg.Listen, cfg.PublicURL, cfg.LocalDesktopAuth = ln.Addr().String(), fmt.Sprintf("http://localhost:%d", ln.Addr().(*net.TCPAddr).Port), true
	h, err := hub.OpenLocalWithAgents(cfg, catalog)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	if setup != nil {
		if err := setup(ctx, h); err != nil {
			h.Close()
			t.Fatal(err)
		}
	}
	h.Started = make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- h.RunOn(ctx, ln) }()
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cancel()
			if err := deepReceive(t, done, "Hub shutdown"); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(stop)
	deepReceive(t, h.Started, "Hub startup")
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	t.Cleanup(client.CloseIdleConnections)
	origin, _ := url.Parse(cfg.PublicURL)
	call := func(method, path, payload string, status int, result any) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, cfg.PublicURL+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", cfg.PublicURL)
		req.Header.Set("Content-Type", "application/json")
		for _, c := range jar.Cookies(origin) {
			if c.Name == auth.CSRFCookie {
				req.Header.Set(auth.CSRFHeader, c.Value)
			}
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			body, _ := io.ReadAll(res.Body)
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, res.StatusCode, status, body)
		}
		if result != nil {
			if err := json.NewDecoder(res.Body).Decode(result); err != nil {
				t.Fatal(err)
			}
		}
	}
	grant, err := h.Auth.DesktopGrant(true)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"grant": grant})
	call("POST", "/api/v1/auth/desktop", string(raw), 200, nil)
	f := botE2EHub{Hub: h, ctx: ctx, call: call}
	f.lead = deepLead(t, f, "project-one")
	return f, stop
}

func TestBotDeepScenarioS7NoChangesWithoutVerify(t *testing.T) {
	s, allowAnswer := deepLeadAnswerScript()
	f := deepP3(t, s, func(home, project string) *autowork.Config { return botAgentAskRunner(t, home, project) }, nil)
	head := p3MergeGit(t, f.project, "rev-parse", "HEAD")
	deepPost(t, f.botE2EHub, f.lead, "deep-no-edits", botAgentCheck)
	var task, child, ask string
	deepWait(t, "fake ACP ask", func() bool {
		return f.Store.DB().QueryRowContext(f.ctx, `SELECT a.id,s.conversation_id,k.message_id FROM auto_work a JOIN bot_agent_sessions s ON s.task_id=a.id JOIN bot_agent_asks k ON k.agent_id=s.id WHERE k.state='open'`).Scan(&task, &child, &ask) == nil
	})
	deepAnswerAsLead(t, f.botE2EHub, child, ask, allowAnswer)
	var state, reason, verify string
	deepWait(t, "zero-change terminal result", func() bool {
		return f.Store.DB().QueryRowContext(f.ctx, `SELECT state,reason,verify FROM auto_work WHERE id=?`, task).Scan(&state, &reason, &verify) == nil && state != "running" && state != "queued"
	})
	var view struct {
		Work struct {
			State, Reason string
			VerifyExit    *int `json:"verify_exit"`
		}
	}
	f.call("GET", "/api/v1/tasks/"+task+"/auto-work", "", 200, &view)
	noChange := func(text string) bool {
		return strings.Contains(text, "未改动文件") || strings.Contains(text, "需要你决定") || strings.Contains(text, "review_decision")
	}
	if verify != "" || !noChange(reason) || !noChange(view.Work.Reason) || view.Work.State != state || view.Work.VerifyExit != nil {
		t.Errorf("zero edits without verify presented as successful verification: DB=%s/%q verify=%q API=%+v", state, reason, verify, view.Work)
	}
	if got := p3MergeGit(t, f.project, "rev-parse", "HEAD"); got != head {
		t.Errorf("zero edits moved the project head from %s to %s", head, got)
	}
	if status := p3MergeGit(t, f.project, "status", "--porcelain"); status != "" {
		t.Errorf("zero edits changed the project checkout: %s", status)
	}
	var notice sql.NullString
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT m.content FROM messages m JOIN bot_messages b ON b.id=m.id WHERE b.conversation_id=? AND b.kind='report' AND EXISTS(SELECT 1 FROM json_each(b.about) x WHERE json_extract(x.value,'$.id')=?) ORDER BY b.message_seq DESC LIMIT 1`, f.lead.ID, task).Scan(&notice); err != nil || !noChange(notice.String) {
		t.Errorf("lead did not get a zero-change or decision notice: %q (%v)", notice.String, err)
	}
}
