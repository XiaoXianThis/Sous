//go:build darwin && arm64 && cgo

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const deepTaskAbout = `EXISTS (SELECT 1 FROM json_each(b.about) a WHERE json_extract(a.value,'$.type')='task' AND json_extract(a.value,'$.id')=?)`

func deepDeliveryTask(t *testing.T, f *p3MergeE2E, title string) string {
	t.Helper()
	var id string
	deepWait(t, "delegated task "+title, func() bool {
		return f.Store.DB().QueryRowContext(f.ctx, `SELECT id FROM auto_work WHERE project_id='project-one' AND title=? AND execution_protocol=?`, title, store.BotAgentWorkProtocol).Scan(&id) == nil
	})
	return id
}

func deepReport(t *testing.T, f *p3MergeE2E, task, contains string) (id, body string) {
	t.Helper()
	deepWait(t, "lead report for "+task+" "+contains, func() bool {
		return f.Store.DB().QueryRowContext(f.ctx, `SELECT b.id,m.content FROM bot_messages b JOIN messages m ON m.id=b.id
			WHERE b.conversation_id=? AND b.kind='report' AND b.sender='system' AND instr(m.content,?)>0 AND `+deepTaskAbout+` ORDER BY b.message_seq LIMIT 1`,
			f.lead.ID, contains, task).Scan(&id, &body) == nil
	})
	return id, body
}

func deepNewDelivery(t *testing.T, script provider.Provider, project string, runner func(string, string) *autowork.Config) *p3MergeE2E {
	t.Helper()
	if project == "" {
		return deepP3(t, script, runner, nil)
	}
	t.Setenv("SOUS_BOT_AGENTS", "1")
	f := newBotE2EHubWithTimeout(t, 45*time.Second, script, func(home string) *autowork.Config { return runner(home, project) }, func(ctx context.Context, h *hub.Hub) error {
		return h.AutoWork.Bind(ctx, "project-one", project)
	}, func(c *hub.LocalAgents) { deepProfiles(c, script) })
	return &p3MergeE2E{botE2EHub: f, t: t, project: project}
}

func deepDeliveryScript(body, title string, observe func(provider.Request) (string, bool)) deepScript {
	review := &p3MergeScript{}
	return func(ctx context.Context, r provider.Request) (provider.Response, error) {
		if r.MaxTokens == 800 && len(r.Tools) == 0 {
			return review.Stream(ctx, r, nil)
		}
		if observe != nil {
			if reply, ok := observe(r); ok {
				return deepText(reply)
			}
		}
		input, id, alias := deepInput(r)
		if input != body {
			return deepTool("stay_silent", struct{}{})
		}
		if alias {
			if _, ok := deepResult(r, "delegate"); ok {
				return deepText("验收要求是 README 非空。")
			}
			a := deepDelegate(id, p3MergeRequest+"x", title)
			a.Verify = "test -s README.md"
			return deepTool("delegate", a)
		}
		if _, ok := deepResult(r, "handoff"); ok {
			return deepTool("stay_silent", struct{}{})
		}
		if result, ok := deepResult(r, "project_list"); ok {
			var projects []struct {
				ID     string
				LeadTo string `json:"lead_to"`
			}
			if err := json.Unmarshal([]byte(result), &projects); err != nil {
				return provider.Response{}, err
			}
			for _, p := range projects {
				if p.ID == "project-one" {
					return deepTool("handoff", botchat.HandoffArgs{MessageID: id, To: p.LeadTo})
				}
			}
			return provider.Response{}, fmt.Errorf("project-one missing from project_list")
		}
		return deepTool("project_list", struct{}{})
	}
}

func deepDeliveryHandoff(t *testing.T, f *p3MergeE2E, body string) (root, alias string) {
	t.Helper()
	sup, err := f.Store.BotMainConversation(f.ctx, event.BotSupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	root = deepPost(t, f.botE2EHub, sup, "deep-delivery", body).MessageID
	deepWait(t, "supervisor handoff", func() bool {
		return f.Store.DB().QueryRowContext(f.ctx, `SELECT b.id FROM bot_messages b JOIN messages m ON m.id=b.id
			WHERE b.conversation_id=? AND b.handoff_by='sup' AND b.sender='user' AND m.original_message_id=?`, f.lead.ID, root).Scan(&alias) == nil
	})
	m, err := f.Store.ResolveMessage(f.ctx, f.lead.ID, alias)
	if err != nil || m.Content != body {
		t.Fatalf("handoff lost original text: %q (%v)", m.Content, err)
	}
	deepReply(t, f.botE2EHub, f.lead, alias)
	return root, alias
}

func deepRequestParts(r provider.Request) []string {
	var parts []string
	for _, m := range r.Messages {
		for _, p := range m.Parts {
			if p.Text != "" {
				parts = append(parts, html.UnescapeString(p.Text))
			}
		}
	}
	return parts
}

func TestBotDeepScenarioS8ReportWakeIsCompact(t *testing.T) {
	const body, title = "请转交 project-one 核对 README", "wake fixture"
	const sentinel = "WAKE-PRIVATE-REPORT-SECOND-LINE"
	requests := make(chan []string, 64)
	s := deepDeliveryScript(body, title, func(r provider.Request) (string, bool) {
		select {
		case requests <- deepRequestParts(r):
		default:
		}
		return "", false
	})
	f := deepNewDelivery(t, s, "", func(home, project string) *autowork.Config {
		c := p3MergeRunner(t, home, project)
		deepPatchDeliveryRunner(t, c, `"transcript_tail":"ACP process text"`, `"transcript_tail":"ACP process text\n`+sentinel+`"`)
		return c
	})
	deepDeliveryHandoff(t, f, body)
	task := deepDeliveryTask(t, f, title)
	report, _ := deepReport(t, f, task, "执行已验证")
	var detail json.RawMessage
	f.call("GET", "/api/v1/auto-tasks/"+task, "", 200, &detail)
	if !strings.Contains(string(detail), sentinel) {
		t.Fatalf("authorized task detail missing transcript: %s", detail)
	}
	var tasks json.RawMessage
	f.call("GET", "/api/v1/auto-tasks", "", 200, &tasks)
	if strings.Contains(string(tasks), sentinel) || strings.Contains(string(tasks), "transcript_tail") {
		t.Fatalf("task list leaked transcript: %s", tasks)
	}
	for {
		parts := deepReceive(t, requests, "provider request containing report wake "+report)
		all := strings.Join(parts, "\n")
		if !strings.Contains(all, report) {
			continue
		}
		if strings.Contains(all, sentinel) {
			t.Error("lead wake received the multiline report body")
		}
		var notices []string
		for _, part := range parts {
			for _, line := range strings.Split(part, "\n") {
				if strings.Contains(line, task) && !strings.HasPrefix(line, "团队 ") {
					notices = append(notices, line)
				}
			}
		}
		if len(notices) != 1 || strings.TrimSpace(strings.ReplaceAll(notices[0], task, "")) == "" {
			t.Errorf("expected one explanatory wake line with task reference; got %q", notices)
		}
		return
	}
}

func TestBotDeepScenarioS9MessageFlagSummaries(t *testing.T) {
	first := strings.Repeat("多🧪", 33)
	body := "# **" + first + "**\n\n第二行不应进入摘要。"
	const title = "summary fixture"
	f := deepNewDelivery(t, deepDeliveryScript(body, title, nil), "", func(home, project string) *autowork.Config {
		c := p3MergeRunner(t, home, project)
		deepPatchDeliveryRunner(t, c, "if [ -f emit-fixture-report ]; then", "if true; then")
		return c
	})
	root, _ := deepDeliveryHandoff(t, f, body)
	task := deepDeliveryTask(t, f, title)
	report, _ := deepReport(t, f, task, "执行已验证")
	sup, err := f.Store.BotMainConversation(f.ctx, event.BotSupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct{ name, conversation, predicate, key, want string }{
		{"handoff", sup.ID, `json_extract(b.flags,'$.handoff.original_message_id')=?`, root, string([]rune(first)[:60]) + "…"},
		{"delegate", f.lead.ID, `b.kind='delegate' AND ` + deepTaskAbout, task, title},
		{"report", f.lead.ID, `b.id=?`, report, "Edited README"},
	}
	for _, tc := range checks {
		var id string
		var persisted sql.NullString
		field := "$.summary"
		if tc.name == "report" {
			field = "$.result_summary"
		}
		if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT b.id,json_extract(b.flags,?) FROM bot_messages b
			WHERE b.conversation_id=? AND `+tc.predicate, field, tc.conversation, tc.key).Scan(&id, &persisted); err != nil {
			t.Errorf("find %s message: %v", tc.name, err)
			continue
		}
		checkSummary := func(field, got string) {
			if got == "" || strings.ContainsAny(got, "\r\n  ") || utf8.RuneCountInString(strings.TrimSuffix(got, "…")) > 60 || got != tc.want {
				t.Errorf("%s %s=%q, want %q", tc.name, field, got, tc.want)
			}
		}
		checkSummary("store flags.summary", persisted.String)

		var page struct {
			Messages []struct {
				ID            string `json:"id"`
				Summary       string `json:"summary"`
				ResultSummary string `json:"result_summary"`
			} `json:"messages"`
		}
		f.call("GET", "/api/v1/conversations/"+tc.conversation+"/messages?around="+url.QueryEscape(id), "", 200, &page)
		found := false
		for _, m := range page.Messages {
			if m.ID == id {
				if tc.name == "report" {
					checkSummary("API result_summary", m.ResultSummary)
					if m.Summary != "" {
						t.Errorf("ACP text exposed as legacy summary: %q", m.Summary)
					}
				} else {
					checkSummary("API top-level summary", m.Summary)
				}
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s message %s missing from the conversation API", tc.name, id)
		}
	}
}

func TestBotDeepScenarioS10SameStateReportDeduplication(t *testing.T) {
	f := deepP3(t, &p3MergeScript{}, func(home, project string) *autowork.Config { return p3MergeRunner(t, home, project) }, nil)
	p3MergeGit(t, f.project, "switch", "--detach", "HEAD")
	deepPost(t, f.botE2EHub, f.lead, "deep-repeat-block", p3MergeRequest+"x")
	task := deepDeliveryTask(t, f, "merge fixture x")
	first, _ := deepReport(t, f, task, "")
	// Change the trusted observation, not the terminal state. An identical
	// reason would short-circuit before entering the real report producer.
	_, err := f.Log.Write(f.ctx, func(w *store.Writer) error {
		return f.AutoWork.BlockUnlaunchedAgentWork(f.ctx, w, task, "binding_changed")
	})
	if err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT reason FROM auto_work WHERE id=?`, task).Scan(&reason); err != nil || reason != "binding_changed" || deepTaskState(t, f.botE2EHub, task) != autowork.StateBlocked {
		t.Fatalf("second block was not committed: %q (%v)", reason, err)
	}
	var count int
	var retained string
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*),min(b.id) FROM bot_messages b WHERE b.conversation_id=? AND b.kind='report' AND `+deepTaskAbout, f.lead.ID, task).Scan(&count, &retained); err != nil || count != 1 || retained != first {
		t.Errorf("two blocked observations produced %d reports; first=%s retained=%s (%v)", count, first, retained, err)
	}
}

func deepPatchDeliveryRunner(t *testing.T, cfg *autowork.Config, old, replacement string) {
	t.Helper()
	raw, err := os.ReadFile(cfg.Runner)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), old) != 1 {
		t.Fatalf("runner patch did not find one occurrence of %q", old)
	}
	if err := os.WriteFile(cfg.Runner, []byte(strings.Replace(string(raw), old, replacement, 1)), 0o700); err != nil {
		t.Fatal(err)
	}
}

func deepDeliveryIdle(t *testing.T, f *p3MergeE2E) {
	t.Helper()
	deepWait(t, "no live task leases or running work", func() bool {
		var running int
		leases, err := f.Store.ActiveResourceLeases(f.ctx)
		return err == nil && len(leases) == 0 && f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM auto_work WHERE state IN ('queued','running','interrupted')`).Scan(&running) == nil && running == 0
	})
}

func deepExactReplies(t *testing.T, f *p3MergeE2E, ids ...string) {
	t.Helper()
	for _, id := range ids {
		var n int
		if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM messages m JOIN bot_messages b ON m.id=b.id WHERE b.conversation_id=? AND b.kind='chat' AND b.sender=? AND m.bot_reply_id=?`,
			f.lead.ID, "bot:"+f.lead.BotID, id).Scan(&n); err != nil || n != 1 {
			t.Errorf("message %s: %d lead replies, want one (%v)", id, n, err)
		}
	}
}

func TestBotDeepScenarioS11HandoffToWriteback(t *testing.T) {
	for _, mode := range []string{"plain", "git"} {
		t.Run(mode, func(t *testing.T) {
			const branch = "delivery-fixture"
			const ref = "refs/heads/" + branch
			var project, base, main string
			outcome := "已写回项目"
			if mode == "git" {
				project = botAgentGitFixture(t)
				main = p3MergeGit(t, project, "rev-parse", "refs/heads/main")
				p3MergeGit(t, project, "switch", "-c", branch)
				p3MergeGit(t, project, "-c", "user.name=Sous Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "distinct fixture base")
				base = p3MergeGit(t, project, "rev-parse", ref)
				outcome = "已合并到项目"
			} else {
				project = botAgentProjectDir(t)
				deepFile(t, filepath.Join(project, "README.md"), "original\n")
			}
			const body, title = "请主管转交 project-one，更新 README 并验收。", "deep delivery writeback"
			const leadReport = "README 已通过验收并写入项目。"
			s := deepDeliveryScript(body, title, func(r provider.Request) (string, bool) {
				text, _, _ := deepInput(r)
				return leadReport, strings.Contains(text, outcome)
			})
			f := deepNewDelivery(t, s, project, func(home, project string) *autowork.Config {
				deepFile(t, filepath.Join(home, "hold-first"), "")
				cfg := p3MergeRunner(t, home, project)
				if mode == "git" {
					deepPatchDeliveryRunner(t, cfg, `refs/heads/main ] && [ -n "$base" ]`, ref+` ] && [ "$base" = `+base+` ] && [ "$verify" = 'test -s README.md' ]`)
				}
				return cfg
			})
			_, alias := deepDeliveryHandoff(t, f, body)
			task := deepDeliveryTask(t, f, title)
			deepWait(t, "running staged edit", func() bool {
				_, err := os.Stat(filepath.Join(f.Cfg.DataDir, "first-copy-ready"))
				return err == nil && deepTaskState(t, f.botE2EHub, task) == autowork.StateRunning
			})
			deepFile(t, filepath.Join(f.Cfg.DataDir, "release-first"), "")
			approval := f.approval(task)
			var detail struct {
				State, Phase          string
				VerificationPerformed bool `json:"verification_performed"`
				VerifyExit            int  `json:"verify_exit"`
			}
			f.call("GET", "/api/v1/auto-tasks/"+task, "", 200, &detail)
			if detail.State != autowork.StateDone || !detail.VerificationPerformed || detail.VerifyExit != 0 || !strings.Contains(detail.Phase, "等待改动审查") {
				t.Errorf("preapproval task lacks verified review state: %+v", detail)
			}
			var todoPage struct {
				Todos []botchat.Todo `json:"todos"`
			}
			f.call("GET", "/api/v1/todos?kind=blocked_change&bot_id="+f.lead.BotID, "", 200, &todoPage)
			if len(todoPage.Todos) != 1 || todoPage.Todos[0].SourceID != task || todoPage.Todos[0].ReasonCode != "needs_review" || todoPage.Todos[0].Title != "审查已通过，等你确认合并" {
				t.Fatalf("approval todo does not expose the current review wording: %+v", todoPage.Todos)
			}
			if candidate := todoPage.Todos[0].MergeTodo; candidate == nil || candidate.TaskID != task ||
				candidate.Revision != approval.CandidateRev || candidate.Reason != "needs_review" || !candidate.Approval {
				t.Fatalf("approval todo does not expose its current candidate: %+v", candidate)
			}
			entries, err := f.Store.MergeCandidates(f.ctx, "project-one", 10)
			if err != nil || len(entries) != 1 || entries[0].TaskID != task || entries[0].SourceBaseOID != base || (mode == "git" && (entries[0].TargetRef != ref || approval.TargetOID != base)) || (mode == "plain" && entries[0].TargetRef != "") {
				t.Fatalf("candidate has wrong review/base/target: %+v, selection=%+v (%v)", entries, approval, err)
			}
			assertBytes := func(want string) {
				t.Helper()
				got, err := os.ReadFile(filepath.Join(project, "README.md"))
				if err != nil || string(got) != want {
					t.Fatalf("working tree bytes=%q, want %q (%v)", got, want, err)
				}
			}
			assertBytes("original\n")
			deepReport(t, f, task, "执行已验证")
			f.approve(task, approval)
			f.wait("approved writeback", func() bool { m := f.merge(task); return m != nil && m.State == "merged" })
			var team struct {
				Items []struct {
					TaskID string `json:"task_id"`
					State  string `json:"state"`
				}
			}
			f.call("GET", "/api/v1/bots/"+f.lead.BotID+"/team?include_finished=1", "", 200, &team)
			foundMerged := false
			for _, item := range team.Items {
				foundMerged = foundMerged || item.TaskID == task && item.State == autowork.StateMerged
			}
			if !foundMerged {
				t.Errorf("merged delivery did not project as merged for the task card: %+v", team.Items)
			}
			assertBytes("x\n")
			if mode == "git" {
				if p3MergeGit(t, project, "symbolic-ref", "HEAD") != ref || p3MergeGit(t, project, "rev-parse", ref+"^1") != base || p3MergeGit(t, project, "rev-parse", "refs/heads/main") != main || p3MergeGit(t, project, "show", ref+":README.md") != "x" {
					t.Fatal("Git writeback did not advance the selected branch from its pinned base, leaving main untouched")
				}
			}
			deepDeliveryIdle(t, f)
			report, _ := deepReport(t, f, task, outcome)
			// System reports are data, not user instructions: their model reply
			// is correlated by the claimed turn's durable draft, not bot_reply_id.
			deepWait(t, "lead reply from the writeback wake", func() bool {
				var count int
				return f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_turns t, json_each(t.inputs) i
					JOIN messages m ON m.id=json_extract(t.snapshot,'$.draft_id') JOIN bot_messages b ON b.id=m.id
					WHERE t.conversation_id=? AND t.state='done' AND json_extract(i.value,'$.id')=? AND b.sender=? AND m.content=?`,
					f.lead.ID, report, "bot:"+f.lead.BotID, leadReport).Scan(&count) == nil && count == 1
			})
			deepExactReplies(t, f, alias)
			var replies int
			if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM messages m JOIN bot_messages b ON b.id=m.id
				WHERE b.conversation_id=? AND b.sender=? AND m.content=?`, f.lead.ID, "bot:"+f.lead.BotID, leadReport).Scan(&replies); err != nil || replies != 1 {
				t.Errorf("lead writeback replies=%d, want one (%v)", replies, err)
			}
			for _, marker := range []string{"执行已验证", outcome} {
				var reports int
				if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_messages b JOIN messages m ON m.id=b.id
					WHERE b.conversation_id=? AND b.kind='report' AND instr(m.content,?)>0 AND `+deepTaskAbout, f.lead.ID, marker, task).Scan(&reports); err != nil || reports != 1 {
					t.Errorf("%q reports=%d, want one (%v)", marker, reports, err)
				}
			}
		})
	}
}

func TestBotDeepScenarioS12StopThenDelegateAgain(t *testing.T) {
	var target atomic.Pointer[string]
	base := &p3MergeScript{verify: "test -s README.md"}
	s := deepScript(func(ctx context.Context, r provider.Request) (provider.Response, error) {
		body, _, _ := deepInput(r)
		if body == "停止第一项任务" {
			if _, ok := deepResult(r, "stop"); ok {
				return deepText("已处理停止。")
			}
			if id := target.Load(); id != nil {
				return deepTool("stop", botchat.StopArgs{TaskID: *id, Reason: body})
			}
		}
		return base.Stream(ctx, r, nil)
	})
	f := deepP3(t, s, func(home, project string) *autowork.Config {
		deepFile(t, filepath.Join(home, "hold-first"), "")
		deepFile(t, filepath.Join(home, "release-second"), "")
		cfg := p3MergeRunner(t, home, project)
		deepPatchDeliveryRunner(t, cfg, `  hold=release-first`, `  read -r control
  case "$control" in *'"type":"control"'*'"action":"cancel"'*) ;; *) exit 8 ;; esac
  printf '%s\n' '{"version":1,"type":"control_result","id":3,"payload":{"drained":false,"code":"drain_unproven"}}'
  read -r stop
  case "$stop" in *'"type":"control"'*'"action":"stop"'*) ;; *) exit 8 ;; esac
  printf '%s\n' '{"version":1,"type":"control_result","id":4,"payload":{"drained":false,"code":"drain_unproven"}}'
  exit 0`)
		return cfg
	}, nil)
	deepPost(t, f.botE2EHub, f.lead, "deep-first", p3MergeRequest+"x")
	first := deepDeliveryTask(t, f, "merge fixture x")
	deepWait(t, "first live assistant", func() bool {
		_, err := os.Stat(filepath.Join(f.Cfg.DataDir, "first-copy-ready"))
		return err == nil && deepTaskState(t, f.botE2EHub, first) == autowork.StateRunning
	})
	target.Store(&first)
	stop := deepPost(t, f.botE2EHub, f.lead, "deep-stop-first", "停止第一项任务")
	deepReply(t, f.botE2EHub, f.lead, stop.MessageID)
	deepWait(t, "first task cancelled", func() bool { return deepTaskState(t, f.botE2EHub, first) == autowork.StateCancelled })
	deepDeliveryIdle(t, f)
	deepPost(t, f.botE2EHub, f.lead, "deep-second", p3MergeRequest+"y")
	second := deepDeliveryTask(t, f, "merge fixture y")
	approval := f.approval(second)
	if second == first || deepTaskState(t, f.botE2EHub, second) != autowork.StateDone {
		t.Fatal("replacement did not finish independently")
	}
	f.approve(second, approval)
	f.merged(second, approval.CandidateTreeOID)
	if got := p3MergeGit(t, f.project, "show", "HEAD:README.md"); got != "y" {
		t.Fatalf("replacement writeback has %q, want y", got)
	}
	deepDeliveryIdle(t, f)
	var acquired int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_work_leases WHERE task_id=? AND kind=?`, first, store.WorkExecution).Scan(&acquired); err != nil || acquired != 1 || deepTaskState(t, f.botE2EHub, first) != autowork.StateCancelled {
		t.Fatalf("first task resumed or was reused: execution leases=%d (%v)", acquired, err)
	}
}
