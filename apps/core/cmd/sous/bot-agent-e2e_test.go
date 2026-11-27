//go:build darwin && arm64 && cgo

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestDesktopAgentAskAndStopE2E(t *testing.T) {
	t.Run("answer from todo", func(t *testing.T) { runDesktopAgentAsk(t, "answer") })
	t.Run("late answer receipt", func(t *testing.T) { runDesktopAgentAsk(t, "late") })
	t.Run("stop with host fence", func(t *testing.T) { runDesktopAgentAsk(t, "stop") })
	t.Run("recover once after process loss", func(t *testing.T) { runDesktopAgentAsk(t, "recover") })
	t.Run("unproven fence retains the lease", func(t *testing.T) { runDesktopAgentAsk(t, "unproven-fence") })
	t.Run("loss before ready has no durable baseline", func(t *testing.T) { runDesktopAgentAsk(t, "pre-ready-loss") })
	t.Run("detached checkout blocks before launch", func(t *testing.T) { runDesktopAgentAsk(t, "detached") })
	t.Run("detached after pin blocks before launch", func(t *testing.T) { runDesktopAgentAsk(t, "detached-cached") })
}

func TestDesktopAgentModelProtocolMismatchE2E(t *testing.T) {
	runDesktopAgentAsk(t, "model-protocol")
}

func TestDesktopAgentVerificationFailureE2E(t *testing.T) {
	t.Run("missing command names the toolchain", func(t *testing.T) { runDesktopAgentAsk(t, "verify-fail") })
	t.Run("failing command stays generic", func(t *testing.T) { runDesktopAgentAsk(t, "verify-exit1") })
}

func TestDesktopAgentQuotaWithoutHostProofE2E(t *testing.T) {
	runDesktopAgentAsk(t, "quota")
}

func TestDesktopAgentQuotaContinuationE2E(t *testing.T) {
	t.Run("continues on the same session", func(t *testing.T) { runDesktopAgentAsk(t, "quota-continue") })
	t.Run("quiesce refusal drains and blocks", func(t *testing.T) { runDesktopAgentAsk(t, "quota-fail") })
}

const botAgentOtherPoolCheck = "Use the second fixture pool to check README."

type botAgentTwoPoolLead struct {
	*botWorkScript
	delegated atomic.Bool
}

func (s *botAgentTwoPoolLead) Stream(ctx context.Context, req provider.Request, emit func(provider.Delta)) (provider.Response, error) {
	if !s.delegated.Load() {
		for _, message := range slices.Backward(req.Messages) {
			if !strings.Contains(message.PlainText(), botAgentOtherPoolCheck) {
				continue
			}
			for _, part := range message.Parts {
				if _, label, ok := strings.Cut(part.Text, " · "); ok && strings.Contains(part.Text, "消息 #") {
					id, _, _ := strings.Cut(label, "<")
					id, _, _ = strings.Cut(id, " ")
					raw, err := json.Marshal(botchat.DelegateArgs{AuthorizationID: id, Title: "Second pool check", Brief: botAgentOtherPoolCheck,
						Acceptance: "Report without edits", Helper: "opencode", Kind: "dev", Deadline: time.Now().Add(time.Minute).UnixMilli(),
						Scope: botchat.Scope{Objects: []botchat.ObjectRef{{Type: botchat.ObjectProject, ID: "project-one"}}, Operations: []botchat.Operation{botchat.OpExecute}}})
					if err != nil {
						return provider.Response{}, err
					}
					s.delegated.Store(true)
					return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{
						ToolCall: &provider.ToolCall{ID: "delegate-other-pool", Name: "delegate", Args: raw},
					}}}}, nil
				}
			}
			return provider.Response{}, fmt.Errorf("second pool fixture input not found")
		}
	}
	return s.botWorkScript.Stream(ctx, req, emit)
}

type botAgentQuotaScript struct{ retry string }

func (botAgentQuotaScript) Name() string { return "bot-agent-quota-fixture" }

func (s botAgentQuotaScript) Stream(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
	return provider.Response{}, &provider.APIError{Status: http.StatusTooManyRequests, Body: "fixture throttle",
		RetryAfter: s.retry, ReceivedAt: time.Now()}
}

func botAgentGitFixture(t *testing.T) string {
	t.Helper()
	project := botAgentProjectDir(t)
	initBotWorkGitFixture(t, project)
	return project
}

func botAgentProjectDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	// The native picker authorizes canonical project locations, not the macOS
	// system temporary tree. Use a private disposable project under the home.
	project, err := os.MkdirTemp(home, "sous-agent-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(project); err != nil {
			t.Error(err)
		}
	})
	return project
}

// The wrapper detaches this disposable checkout at the end of the HEAD-file
// discovery call, after Git has already returned a valid attached copy pin.
// Without the admission recheck the Hub seals and invokes the runner.
func detachAfterAgentPin(t *testing.T, project string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	quote := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\"'\"'") + "'" }
	dir := t.TempDir()
	script := `#!/bin/sh
set -eu
git=` + quote(git) + `
if [ "$PWD" = ` + quote(project) + ` ]; then
  case " $* " in
    *' --git-path HEAD '*)
      "$git" "$@"
      "$git" switch -q --detach HEAD
      exit 0 ;;
  esac
fi
exec "$git" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func runDesktopAgentAsk(t *testing.T, mode string) {
	t.Helper()
	t.Setenv("SOUS_BOT_AGENTS", "1")
	leadError := make(chan error, 1)
	script := &botWorkScript{p3: true, onError: func(err error) {
		select {
		case leadError <- err:
		default:
		}
	}}
	var protocolProvider provider.Provider
	if mode == "model-protocol" {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
				t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"/private/provider-path with upstream-id and example-secret does not support Responses API"}}`))
		}))
		t.Cleanup(upstream.Close)
		var err error
		protocolProvider, err = provider.New(provider.Config{Kind: "openai-responses", BaseURL: upstream.URL + "/v1"})
		if err != nil {
			t.Fatal(err)
		}
	}
	var lead provider.Provider = script
	if mode == "quota" {
		lead = &botAgentTwoPoolLead{botWorkScript: script}
	}
	project := botAgentGitFixture(t)
	switch mode {
	case "detached":
		botWorkGit(t, project, "switch", "--detach", "HEAD")
	case "detached-cached":
		detachAfterAgentPin(t, project)
	}
	detached := mode == "detached" || mode == "detached-cached"
	quotaControl := mode == "quota-continue" || mode == "quota-fail"
	timeout := 12 * time.Second
	if quotaControl || mode == "quota" {
		timeout = 25 * time.Second
	}
	f := newBotE2EHubWithTimeout(t, timeout, lead, func(home string) *autowork.Config {
		if mode != "answer" && mode != "stop" && !detached {
			if err := os.WriteFile(filepath.Join(home, mode+"-fixture"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return botAgentAskRunner(t, home, project)
	}, func(ctx context.Context, h *hub.Hub) error {
		if !h.Store.BotAgentsEnabled() {
			return fmt.Errorf("synthetic P3 profile did not enable the Hub")
		}
		if mode == "quota" {
			h.AutoWork.Slots = 2
		}
		return h.AutoWork.Bind(ctx, "project-one", project)
	}, func(c *hub.LocalAgents) {
		c.AgentProbeTimeout = 30 * time.Second // The fixture starts a real shell before P3 is enabled.
		c.AgentProfiles = func(id, version, source string) (guestwork.SessionCapabilities, bool) {
			a, ok := guestwork.AgentByID(id)
			return guestwork.SessionCapabilities{MCP: true, MultiTurn: true, Cancel: true, AcceptResponse: true, FreshRecovery: true},
				ok && (id == guestwork.HelperCodex || mode == "quota" && id == "opencode") && version == a.Version && source == guestwork.SourceSous
		}
		c.AgentModels = func(identity, id string) (hub.DesktopAgentModel, bool) {
			if mode == "quota" && id == "opencode" {
				return hub.DesktopAgentModel{SlotID: "other-scripted-slot", SlotRevision: 1,
					Model: autowork.Model{ID: "scripted-helper", Identity: identity, Provider: script}}, identity != ""
			}
			var model provider.Provider = script
			if mode == "quota" {
				model = botAgentQuotaScript{retry: "60"}
			} else if quotaControl {
				model = botAgentQuotaScript{retry: "5"}
			} else if protocolProvider != nil {
				model = protocolProvider
			}
			return hub.DesktopAgentModel{SlotID: "scripted-slot", SlotRevision: 1,
				Model: autowork.Model{ID: "scripted-helper", Identity: identity, Provider: model}}, identity != "" && id == guestwork.HelperCodex
		}
	})
	f.call("POST", "/api/v1/conversations/"+f.lead.ID+"/messages", `{"client_message_id":"agent-launch","body":"`+botAgentCheck+`"}`, 202, nil)
	checkFixture := func() {
		t.Helper()
		select {
		case err := <-leadError:
			t.Fatalf("lead fixture: %v", err)
		default:
		}
		if b, err := os.ReadFile(filepath.Join(f.Cfg.DataDir, "agent-runner-error")); err == nil {
			t.Fatalf("agent runner fixture: %s", b)
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if quotaControl {
		assertDesktopQuotaContinuation(t, f, mode == "quota-fail", checkFixture)
		return
	}
	budget := 10 * time.Second
	if mode == "quota" {
		budget = 20 * time.Second
	}
	deadline, cancel := context.WithTimeout(f.ctx, budget)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	wait := func(what string, check func() bool) {
		t.Helper()
		for !check() {
			checkFixture()
			select {
			case <-deadline.Done():
				t.Fatalf("timed out waiting for %s", what)
			case <-tick.C:
			}
		}
	}
	if detached || mode == "unproven-fence" || mode == "pre-ready-loss" || mode == "model-protocol" || mode == "verify-fail" || mode == "verify-exit1" {
		var todos struct{ Todos []store.BotTodo }
		wait("blocked work todo", func() bool {
			f.call("GET", "/api/v1/todos?kind=blocked_work", "", 200, &todos)
			return len(todos.Todos) == 1
		})
		var copies int
		var protocol, state string
		todo := todos.Todos[0]
		err := f.Store.DB().QueryRowContext(f.ctx, `SELECT execution_protocol,state,(SELECT COUNT(*) FROM bot_agent_copies WHERE task_id=a.id)
		 FROM auto_work a WHERE id=?`, todo.SourceID).Scan(&protocol, &state, &copies)
		if err != nil || protocol != store.BotAgentWorkProtocol || state != autowork.StateBlocked {
			t.Fatalf("expected blocked P3 work: %+v, %q %q (%v)", todo, protocol, state, err)
		}
		if mode == "model-protocol" {
			msg, err := f.Store.ResolveMessage(f.ctx, todo.ConversationID, todo.MessageID)
			const want = "仅支持 Chat Completions 时，请将子 agent 的模型 API 类型改为 OpenAI Chat。"
			if todo.ReasonCode != store.BlockedWorkModelProtocolMismatch || msg.Content != want || err != nil || copies != 1 {
				t.Fatalf("expected safe protocol hint with retained copy: code=%q body=%q copies=%d err=%v", todo.ReasonCode, msg.Content, copies, err)
			}
			leases, err := f.Store.ActiveResourceLeases(f.ctx)
			if err != nil || len(leases) != 0 {
				t.Fatalf("proved host drain must release the lease: %+v (%v)", leases, err)
			}
		} else if mode == "verify-fail" || mode == "verify-exit1" {
			msg, err := f.Store.ResolveMessage(f.ctx, todo.ConversationID, todo.MessageID)
			wantCode, wantText, diag := store.BlockedWorkVerificationMissing, "找不到验收命令", "sous-diag verification_command_not_found"
			if mode == "verify-exit1" {
				wantCode, wantText, diag = store.BlockedWorkVerificationFailed, "自然语言验收条件", "sous-diag verification_failed"
			}
			if todo.ReasonCode != wantCode || !strings.Contains(msg.Content, wantText) || err != nil || copies != 1 {
				t.Fatalf("expected verification todo and retained copy: code=%q copies=%d err=%v", todo.ReasonCode, copies, err)
			}
			leases, err := f.Store.ActiveResourceLeases(f.ctx)
			if err != nil || len(leases) != 0 {
				t.Fatalf("verified drain must release the lease: %+v (%v)", leases, err)
			}
			var entries, successes int
			err = f.Store.DB().QueryRowContext(f.ctx, `SELECT (SELECT COUNT(*) FROM bot_merge_entries),
			 (SELECT COUNT(*) FROM bot_work_throttle_observations WHERE json_extract(record,'$.Kind')='success')`).Scan(&entries, &successes)
			if err != nil || entries != 0 || successes != 1 {
				t.Fatalf("expected model success but no candidate: entries=%d success=%d err=%v", entries, successes, err)
			}
			logs, err := filepath.Glob(filepath.Join(f.Cfg.DataDir, "agent-runs", "*", "diagnostics.log"))
			if err != nil || len(logs) != 1 {
				t.Fatalf("expected one local diagnostics log: %v (%v)", logs, err)
			}
			log, err := os.ReadFile(logs[0])
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, line := range strings.Split(strings.TrimSuffix(string(log), "\n"), "\n") {
				switch line {
				case "sous-diag agent_started", "sous-diag agent_working", "sous-diag agent_terminal", diag, "sous-diag runner_exit_ok":
					seen[line] = true
				default:
					t.Fatal("unexpected diagnostic line")
				}
			}
			for _, line := range []string{"sous-diag agent_started", "sous-diag agent_terminal", diag, "sous-diag runner_exit_ok"} {
				if !seen[line] {
					t.Errorf("missing diagnostic %s", line)
				}
			}
		} else if detached {
			var intents int
			err := f.Store.DB().QueryRowContext(f.ctx, `SELECT COUNT(*) FROM events WHERE type IN (?, ?, ?, ?, ?)`,
				event.BotAgentCopyPut, event.BotAgentLeaseAcquired, event.BotAgentSessionPut, event.BotAgentInterruptPut, event.BotAgentPromptBegun).Scan(&intents)
			if todo.ReasonCode != "detached_head" || copies != 0 || intents != 0 || err != nil {
				t.Fatalf("detached HEAD must block before launch: %+v, copies=%d intents=%d (%v)", todo, copies, intents, err)
			}
		} else {
			if todo.ReasonCode != "recovery_evidence_incomplete" || copies != 1 {
				t.Fatalf("unproven fence must retain the copy: %+v, copies=%d", todo, copies)
			}
			assertUnprovenDesktopFence(t, f, todo.SourceID, mode == "pre-ready-loss")
		}
		return
	}
	teamPath := "/api/v1/bots/" + f.lead.BotID + "/team?include_finished=1"
	if mode == "quota" {
		var throttled store.AgentRef
		var originalLeaseID string
		wait("throttled turn to settle while its lease stays held", func() bool {
			var team httpapi.AgentTeamView
			f.call("GET", teamPath, "", 200, &team)
			if len(team.Items) != 1 || team.Items[0].AgentID == "" {
				return false
			}
			item := team.Items[0]
			turn, err := f.Store.AgentPromptByKey(deadline, item.AgentID, "launch")
			if err != nil || turn.State != "done" {
				return false
			}
			match := slices.IndexFunc(team.Pools, func(p httpapi.QuotaPoolView) bool { return p.ID == item.PoolID })
			if match < 0 || team.Pools[match].State != "cooldown" || team.Pools[match].RetryAt <= time.Now().UnixMilli() {
				t.Fatalf("upstream 429 did not cool its bound pool: %+v", team.Pools)
			}
			a, err := f.Store.AgentForTask(deadline, item.TaskID)
			if err != nil || a.SessionIncarnation != 1 || a.RuntimeEpoch != 1 || a.State == "waiting_quota" || item.Phase == "waiting_quota" {
				t.Fatalf("missing host proof must not park or replace the session: %+v (%v)", a, err)
			}
			live, err := f.Store.ActiveResourceLeases(deadline)
			if err != nil || len(live) != 1 || live[0].TaskID != a.TaskID || live[0].RuntimeEpoch != a.RuntimeEpoch || live[0].State != "active" ||
				team.RunningCount != 1 || team.Pools[match].ActiveLeases != 1 {
				t.Fatalf("missing host proof must leave the execution lease active: %+v (%v)", live, err)
			}
			var cooledLease string
			err = f.Store.DB().QueryRowContext(deadline, `SELECT o.lease_id FROM bot_work_throttle_observations o
			 JOIN bot_work_leases l ON l.id=o.lease_id WHERE l.task_id=?`, a.TaskID).Scan(&cooledLease)
			if err != nil || cooledLease != live[0].ID {
				t.Fatalf("the lease that observed the throttle must still be held: %q (%v)", cooledLease, err)
			}
			if _, err := os.Stat(filepath.Join(f.Cfg.DataDir, "fenced")); !os.IsNotExist(err) {
				t.Fatalf("runner must not be fenced or restarted on this throttle: %v", err)
			}
			throttled, originalLeaseID = a, live[0].ID
			return true
		})
		f.call("POST", "/api/v1/conversations/"+f.lead.ID+"/messages",
			`{"client_message_id":"other-pool-launch","body":"`+botAgentOtherPoolCheck+`"}`, 202, nil)
		wait("second agent to finish on an independent pool", func() bool {
			var second, state, reason string
			if err := f.Store.DB().QueryRowContext(deadline, `SELECT id,state,reason FROM auto_work WHERE helper='opencode'`).Scan(&second, &state, &reason); err != nil {
				return false
			}
			if state == autowork.StateBlocked {
				t.Fatalf("second pool task blocked: %s", reason)
			}
			if state != autowork.StateDone {
				return false
			}
			a, err := f.Store.AgentForTask(deadline, second)
			if err != nil || a.State != "ended" || a.Pool.PoolID == throttled.Pool.PoolID || a.ID == throttled.ID {
				t.Fatalf("second task did not finish on an independent session and pool: %+v (%v)", a, err)
			}
			pool, err := f.Store.QuotaPool(deadline, throttled.Pool.PoolID)
			if err != nil || pool.CooldownUntil <= time.Now().UnixMilli() {
				t.Fatalf("original pool did not remain in cooldown: %+v (%v)", pool, err)
			}
			live, err := f.Store.ActiveResourceLeases(deadline)
			if err != nil || len(live) != 1 || live[0].ID != originalLeaseID || live[0].State != "active" {
				t.Fatalf("original agent lost its active lease while the other pool ran: %+v (%v)", live, err)
			}
			return true
		})
		return
	}
	var recoveryInput botchat.PostedMessage
	var beforeRecovery store.AgentRef
	const recoveryBody = "fixture instruction queued before session loss"
	if mode == "recover" {
		wait("initial prompt at the runner", func() bool {
			_, err := os.Stat(filepath.Join(f.Cfg.DataDir, "initial-prompt.json"))
			return err == nil
		})
		var team httpapi.AgentTeamView
		f.call("GET", teamPath, "", 200, &team)
		if len(team.Items) != 1 || team.Items[0].ConversationID == "" {
			t.Fatalf("missing original child conversation: %+v", team)
		}
		var err error
		beforeRecovery, err = f.Store.AgentForTask(deadline, team.Items[0].TaskID)
		if err != nil || beforeRecovery.ACPSessionID != "private-fixture-session" {
			t.Fatalf("missing original ACP session: %+v (%v)", beforeRecovery, err)
		}
		f.call("POST", "/api/v1/conversations/"+team.Items[0].ConversationID+"/messages",
			`{"client_message_id":"recovery-input","delivery":"queue","body":"`+recoveryBody+`"}`, 202, &recoveryInput)
		if err := os.WriteFile(filepath.Join(f.Cfg.DataDir, "interrupt-now"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	readTodos := func() []store.BotTodo {
		var page struct{ Todos []store.BotTodo }
		f.call("GET", "/api/v1/todos?kind=ask", "", 200, &page)
		return page.Todos
	}
	// Advance only the current P4 layer's deadline. The live Hub, not the
	// fixture, performs both durable transitions, wakes, and todo creation.
	var source store.CollaborationQuestion
	for _, layer := range []string{"lead", "supervisor"} {
		wait("question at "+layer, func() bool {
			var page struct{ Items []store.CollaborationQuestion }
			f.call("GET", "/api/v1/bot/questions?status=open", "", 200, &page)
			if len(page.Items) != 1 || page.Items[0].HolderLayer != layer {
				return false
			}
			source = page.Items[0]
			if got := readTodos(); len(got) != 0 {
				t.Fatalf("question reached the owner before escalation: %+v", got)
			}
			return true
		})
		duration := 10 * time.Minute
		if layer == "supervisor" {
			duration = 30 * time.Minute
		}
		_, err := f.Log.Write(f.ctx, func(w *store.Writer) error {
			now := time.Now()
			_, err := w.Tx().ExecContext(f.ctx, `UPDATE bot_collaboration_questions SET deadline=?,updated_at=? WHERE source_id=? AND holder=?`, now.UnixMilli(), now.Add(-duration).UnixMilli(), source.SourceID, source.Holder)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var asks []store.BotTodo
	wait("blocking ask in todo list", func() bool { asks = readTodos(); return len(asks) == 1 })
	var timeline struct {
		QuestionEvents []store.CollaborationQuestionEscalation `json:"question_events"`
	}
	f.call("GET", "/api/v1/conversations/"+source.ConversationID+"/messages", "", 200, &timeline)
	if es := timeline.QuestionEvents; len(es) != 2 || es[0].FromLayer != "lead" || es[0].ToLayer != "supervisor" || es[0].WaitedMinutes != 10 || es[1].ToLayer != "user" || es[1].WaitedMinutes != 30 {
		t.Fatalf("persisted escalation timeline: %+v", es)
	}

	var team httpapi.AgentTeamView
	f.call("GET", teamPath, "", 200, &team)
	if team.MaxParallel != 10 || team.RunningCount != 1 || len(team.Items) != 1 ||
		team.Items[0].State != autowork.StateRunning || team.Items[0].Phase != "waiting_answer" ||
		team.Items[0].AgentID == "" || team.Items[0].ConversationID != asks[0].ConversationID || team.Items[0].DelegationID == "" {
		t.Fatalf("unexpected blocked agent snapshot: %+v", team)
	}
	owner := team.Items[0]
	conversationPath := "/api/v1/conversations/" + owner.ConversationID
	var detail struct {
		Conversation struct {
			Agent *httpapi.AgentConversationView
		}
	}
	f.call("GET", conversationPath, "", 200, &detail)
	agent := detail.Conversation.Agent
	if agent == nil || agent.ID != owner.AgentID || agent.DefaultDelivery != "queue" ||
		!slices.Equal(agent.DeliveryModes, []string{"queue", "interrupt"}) || !slices.Equal(agent.DeliveryModes, owner.DeliveryModes) {
		t.Fatalf("conversation and team must publish the same qualified delivery modes: %+v, %+v", agent, owner)
	}
	assertDesktopLaunchPrompt(t, f, owner.AgentID)
	path := conversationPath + "/messages"
	input := botchat.UserMessage{ClientMessageID: "answer-fixture", Body: "fixture answer", ReplyToID: asks[0].SourceID}
	wantState := autowork.StateDone
	if mode == "stop" {
		input = botchat.UserMessage{ClientMessageID: "stop-fixture", Kind: botchat.KindStop, Body: "Stop", DelegationID: owner.DelegationID}
		wantState = autowork.StateCancelled
	}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var posted botchat.PostedMessage
	f.call("POST", path, string(body), 202, &posted)
	if mode != "stop" {
		var delivery string
		err := f.Store.DB().QueryRowContext(f.ctx, `SELECT delivery FROM bot_messages WHERE id=?`, posted.MessageID).Scan(&delivery)
		if err != nil || delivery != agent.DefaultDelivery {
			t.Fatalf("POST without delivery stored %q, GET default was %q (%v)", delivery, agent.DefaultDelivery, err)
		}
	}
	var protocol, state string
	wait(wantState, func() bool {
		err := f.Store.DB().QueryRowContext(deadline, `SELECT execution_protocol,state FROM auto_work WHERE id=?`, owner.TaskID).Scan(&protocol, &state)
		return err == nil && state == wantState
	})
	if protocol != store.BotAgentWorkProtocol || !script.instruction.Load() || len(readTodos()) != 0 {
		t.Fatalf("P3 did not settle the original ask: %q", protocol)
	}
	if mode == "late" {
		var returned, ended int64
		var receipt string
		err := f.Store.DB().QueryRowContext(f.ctx, `SELECT e.seq,t.seq,i.state FROM events e
		 JOIN events t ON t.type=? AND json_extract(t.payload,'$.AgentID')=json_extract(e.payload,'$.AgentID')
		  AND json_extract(t.payload,'$.TurnNo')=json_extract(e.payload,'$.TurnNo') AND json_extract(t.payload,'$.State')='done'
		 JOIN bot_inbox i ON i.message_id=json_extract(e.payload,'$.MessageID') AND i.recipient=?
		 WHERE e.type=? AND json_extract(e.payload,'$.AgentID')=? AND json_extract(e.payload,'$.RequestID')='fixture-ask'
		  AND json_extract(e.payload,'$.Kind')='inbox_returned'`, event.BotAgentPromptState, "agent:"+owner.AgentID,
			event.BotAgentDeliverySeen, owner.AgentID).Scan(&returned, &ended, &receipt)
		if err != nil || returned <= ended || receipt != "delivered" {
			t.Fatalf("late receipt should be recorded after the original turn ended, without marking it read: %d/%d %q (%v)", ended, returned, receipt, err)
		}
	}
	f.call("GET", teamPath, "", 200, &team)
	if team.RunningCount != 0 || len(team.Items) != 1 || team.Items[0].TaskID != owner.TaskID || team.Items[0].State != wantState {
		t.Fatalf("unexpected terminal team snapshot: %+v", team)
	}
	if _, err := os.Stat(filepath.Join(f.Cfg.DataDir, "fenced")); err != nil {
		t.Fatalf("terminal transition skipped the synthetic host fence: %v", err)
	}
	if mode == "recover" {
		afterRecovery, err := f.Store.AgentForTask(f.ctx, beforeRecovery.TaskID)
		if err != nil || afterRecovery.ID != beforeRecovery.ID || afterRecovery.CopyID != beforeRecovery.CopyID ||
			afterRecovery.DelegationID != beforeRecovery.DelegationID || afterRecovery.ACPSessionID != "recovered-fixture-session" {
			t.Fatalf("fresh ACP session changed the task, delegation or copy: %+v (%v)", afterRecovery, err)
		}
		var epoch, incarnation, attempts, interruption int64
		err = f.Store.DB().QueryRowContext(f.ctx, `SELECT json_extract(a.record,'$.RuntimeEpoch'),json_extract(a.record,'$.SessionIncarnation'),
		 (SELECT COUNT(*) FROM bot_agent_recoveries r WHERE r.agent_id=a.id),
		 (SELECT MAX(interruption_seq) FROM bot_agent_recoveries r WHERE r.agent_id=a.id) FROM bot_agent_sessions a WHERE a.id=?`, owner.AgentID).
			Scan(&epoch, &incarnation, &attempts, &interruption)
		if err != nil || epoch != 2 || incarnation != 2 || attempts != 1 {
			t.Fatalf("recovery did not use exactly one fresh session under a new owner: %d/%d/%d %v", epoch, incarnation, attempts, err)
		}
		key := fmt.Sprintf("recovery:%s:%d", owner.AgentID, interruption)
		intent, err := f.Store.AgentPromptByKey(f.ctx, owner.AgentID, key)
		if err != nil || intent.Kind != "recovery" || !slices.Equal(intent.InputIDs, []string{recoveryInput.MessageID}) {
			t.Fatalf("recovery did not seal the original queued message ID: %+v (%v)", intent, err)
		}
		raw, err := os.ReadFile(filepath.Join(f.Cfg.DataDir, "recovery-prompt.json"))
		if err != nil {
			t.Fatal(err)
		}
		var frame guestwork.SessionFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatal(err)
		}
		var prompt guestwork.PromptInput
		if err := frame.Decode(&prompt); err != nil || !strings.Contains(prompt.Text, recoveryInput.MessageID) || !strings.Contains(prompt.Text, recoveryBody) ||
			!strings.Contains(prompt.Text, beforeRecovery.TaskID) || !strings.Contains(prompt.Text, "不重复已完成的副作用") {
			t.Fatalf("replacement did not receive the authorized child input: %v", err)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(project, "README.md")); err != nil || string(raw) != "original\n" {
		t.Fatalf("work without writeback authority touched original: %q %v", raw, err)
	}
	live, err := f.Store.ActiveResourceLeases(f.ctx)
	if err != nil || len(live) != 0 {
		t.Fatalf("verified completion kept live leases: %+v %v", live, err)
	}
}

func assertDesktopQuotaContinuation(t *testing.T, f botE2EHub, refusal bool, checkFixture func()) {
	t.Helper()
	wait := func(what string, check func() bool) {
		t.Helper()
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for !check() {
			checkFixture()
			select {
			case <-f.ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			case <-tick.C:
			}
		}
	}
	fixture := func(name string) string { return filepath.Join(f.Cfg.DataDir, name) }
	wait("host quiesce request", func() bool {
		_, err := os.Stat(fixture("quota-request"))
		return err == nil
	})
	path := "/api/v1/bots/" + f.lead.BotID + "/team?include_finished=1"
	var team httpapi.AgentTeamView
	f.call("GET", path, "", 200, &team)
	if len(team.Items) != 1 || len(team.Pools) != 1 || team.Items[0].Phase == "waiting_quota" ||
		team.Pools[0].State != "cooldown" || team.Pools[0].ActiveLeases != 1 || team.RunningCount != 1 {
		t.Fatalf("quiesce request without its receipt must retain the pool slot: %+v", team)
	}
	task := team.Items[0].TaskID
	original, err := f.Store.AgentForTask(f.ctx, task)
	if err != nil || original.ACPSessionID == "" || original.SessionIncarnation != 1 {
		t.Fatalf("missing original session: %+v (%v)", original, err)
	}
	live, err := f.Store.ActiveResourceLeases(f.ctx)
	if err != nil || len(live) != 1 || live[0].TaskID != task {
		t.Fatalf("missing original lease: %+v (%v)", live, err)
	}
	old := live[0]
	if err := os.WriteFile(fixture("quota-release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if refusal {
		var page struct{ Todos []store.BotTodo }
		wait("blocked todo after quota drain", func() bool {
			f.call("GET", "/api/v1/todos?kind=blocked_work", "", 200, &page)
			return len(page.Todos) == 1
		})
		if page.Todos[0].SourceID != task || page.Todos[0].ReasonCode != "recovery_evidence_incomplete" {
			t.Fatalf("quiesce refusal did not preserve the blocked task: %+v", page.Todos)
		}
		if _, err := os.Stat(fixture("fenced")); err != nil {
			t.Fatalf("quiesce refusal did not use the terminal host fence: %v", err)
		}
		var release string
		err := f.Store.DB().QueryRowContext(f.ctx, `SELECT json_extract(record,'$.release.Kind') FROM bot_work_leases WHERE id=?`, old.ID).Scan(&release)
		if err != nil || release != "exited" {
			t.Fatalf("quiesce refusal must settle as terminal drain, not pause: %q (%v)", release, err)
		}
		if _, err := os.Stat(fixture("quota-continued")); !os.IsNotExist(err) {
			t.Fatalf("quiesce refusal attempted continuation: %v", err)
		}
		return
	}
	wait("waiting_quota with released pool slot", func() bool {
		f.call("GET", path, "", 200, &team)
		return len(team.Items) == 1 && team.Items[0].State == autowork.StateRunning && team.Items[0].Phase == "waiting_quota" && len(team.Pools) == 1 &&
			team.Pools[0].State == "cooldown" && team.Pools[0].ActiveLeases == 0 && team.RunningCount == 0
	})
	deadline, cancel := context.WithTimeout(f.ctx, 8*time.Second)
	defer cancel()
	for {
		var state, reason, agentState string
		err := f.Store.DB().QueryRowContext(deadline, `SELECT a.state,a.reason,json_extract(s.record,'$.State') FROM auto_work a JOIN bot_agent_sessions s ON s.task_id=a.id WHERE a.id=?`, task).Scan(&state, &reason, &agentState)
		if err == nil && state == autowork.StateDone {
			break
		}
		select {
		case <-deadline.Done():
			t.Fatalf("same-session continuation did not finish: work=%s reason=%s agent=%s err=%v", state, reason, agentState, err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	final, err := f.Store.AgentForTask(f.ctx, task)
	if err != nil || final.ACPSessionID != original.ACPSessionID || final.SessionIncarnation != original.SessionIncarnation ||
		final.RuntimeEpoch != original.RuntimeEpoch || final.Pool != original.Pool {
		t.Fatalf("quota continuation replaced the session or pool: %+v (%v)", final, err)
	}
	openings, err := os.ReadFile(fixture("quota-openings"))
	if err != nil || strings.Count(string(openings), "open\n") != 1 {
		t.Fatalf("quota continuation spawned an extra runner: %q (%v)", openings, err)
	}
	raw, err := os.ReadFile(fixture("quota-continued"))
	var request localrun.AgentQuotaRequest
	if err != nil || json.Unmarshal(raw, &request) != nil || request.Action != "continue" || request.Receipt == nil ||
		request.Receipt.TaskID != task || request.Receipt.AgentID != original.ID || request.Receipt.RuntimeEpoch != original.RuntimeEpoch ||
		request.Receipt.SessionIncarnation != original.SessionIncarnation || request.Receipt.LeaseID != old.ID || request.Receipt.Seq != 1 ||
		request.NextLeaseID == "" || request.NextLeaseID == old.ID {
		t.Fatalf("continue did not use the original receipt and new lease: %+v (%v)", request, err)
	}
	var promptCount, leaseCount int
	var oldRelease, newRelease string
	var oldReleased, newAcquired, sealed int64
	err = f.Store.DB().QueryRowContext(f.ctx, `SELECT
	 (SELECT count(*) FROM bot_agent_turns WHERE agent_id=? AND intent_key LIKE 'quota-continue:%'),
	 (SELECT count(*) FROM bot_work_leases WHERE task_id=? AND kind='execution'),
	 json_extract(old.record,'$.release.Kind'),json_extract(new.record,'$.release.Kind'),
	 json_extract(old.record,'$.ReleasedSeq'),new.acquired_seq,e.seq
	 FROM bot_work_leases old JOIN bot_work_leases new ON new.task_id=old.task_id
	 JOIN bot_agent_turns t ON t.agent_id=? AND t.intent_key LIKE 'quota-continue:%' AND t.state='done'
	 JOIN events e ON e.type=? AND json_extract(e.payload,'$.AgentID')=t.agent_id AND json_extract(e.payload,'$.Key')=t.intent_key
	 WHERE old.id=? AND new.id=?`, original.ID, task, original.ID, event.BotAgentPromptBegun, old.ID, request.NextLeaseID).
		Scan(&promptCount, &leaseCount, &oldRelease, &newRelease, &oldReleased, &newAcquired, &sealed)
	if err != nil || promptCount != 1 || leaseCount != 2 || oldRelease != "paused" || newRelease != "exited" || oldReleased >= newAcquired || newAcquired >= sealed {
		t.Fatalf("expected exactly one sealed continuation after lease reacquisition: prompts=%d leases=%d releases=%s/%s seq=%d/%d/%d (%v)",
			promptCount, leaseCount, oldRelease, newRelease, oldReleased, newAcquired, sealed, err)
	}
	checkpoint, err := f.Store.LatestCheckpoint(f.ctx, original.CopyID)
	if err != nil || checkpoint.Seq <= sealed {
		t.Fatalf("continuation did not record fresh terminal copy evidence: checkpoint=%d seal=%d (%v)", checkpoint.Seq, sealed, err)
	}
}

func assertUnprovenDesktopFence(t *testing.T, f botE2EHub, taskID string, beforeReady bool) {
	t.Helper()
	a, err := f.Store.AgentForTask(f.ctx, taskID)
	wantIncarnation := int64(1)
	if beforeReady {
		wantIncarnation = 0
	}
	if err != nil || a.State != "blocked" || a.RuntimeEpoch != 1 || a.SessionIncarnation != wantIncarnation {
		t.Fatalf("unproven fence settled or replaced the owner: state=%s epoch=%d incarnation=%d (%v)", a.State, a.RuntimeEpoch, a.SessionIncarnation, err)
	}
	live, err := f.Store.ActiveResourceLeases(f.ctx)
	if err != nil || len(live) != 1 || live[0].TaskID != taskID || live[0].State != "active" || live[0].RuntimeEpoch != a.RuntimeEpoch {
		t.Fatalf("unproven fence must keep the original execution lease: %+v (%v)", live, err)
	}
	var attempts int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT COUNT(*) FROM bot_agent_recoveries WHERE agent_id=?`, a.ID).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("unproven fence must not launch a recovery attempt: %d (%v)", attempts, err)
	}
	_, err = os.Stat(filepath.Join(f.Cfg.DataDir, "fenced"))
	if beforeReady && !os.IsNotExist(err) || !beforeReady && err != nil {
		t.Fatalf("fence command should run only with a durable baseline: %v", err)
	}
}

func assertDesktopLaunchPrompt(t *testing.T, f botE2EHub, agentID string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.Cfg.DataDir, "initial-prompt.json"))
	if err != nil {
		t.Fatal(err)
	}
	var frame guestwork.SessionFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	var prompt guestwork.PromptInput
	if err := frame.Decode(&prompt); err != nil || frame.Type != guestwork.Prompt || !strings.Contains(prompt.Text, botAgentCheck) {
		t.Fatalf("fixture did not receive the expected launch brief: %v", err)
	}
	intent, err := f.Store.AgentPromptByKey(f.ctx, agentID, "launch")
	sealed, _ := json.Marshal(prompt.Text)
	if err != nil || intent.Kind != "launch" || intent.IntentHash != fmt.Sprintf("%x", sha256.Sum256(sealed)) {
		t.Fatalf("launch wire text did not match the persisted seal: %v", err)
	}
}

// The control plane and Git source are real. No VM is launched: the runner
// substitutes the native mount, copy checkpoint and terminal fence receipts.
func botAgentAskRunner(t *testing.T, home, project string) *autowork.Config {
	t.Helper()
	cfg := botWorkFixture(t, home)
	if err := os.Mkdir(cfg.RuntimeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	identity, err := localrun.IdentifySource(project)
	if err != nil {
		t.Fatal(err)
	}
	physical, isGit, err := localrun.ProjectPhysicalKey(t.Context(), project, identity)
	if err != nil || !isGit {
		t.Fatalf("cannot identify temporary Git project: %v", err)
	}
	for name, value := range map[string]string{"project-identity": identity, "project-physical-key": physical} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(home, "agent-runner")
	const fixture = `#!/bin/sh
set -eu
command=$1
case "$command" in
identify) read -r identity < project-identity; printf '"%s"\n' "$identity"; exit 0 ;;
agent-protocol) printf '%s\n' '{"version":1}'; exit 0 ;;
agent-quota-protocol)
  [ -f quota-continue-fixture ] || [ -f quota-fail-fixture ] || exit 1
  printf '%s\n' '{"version":1}'; exit 0 ;;
agent-fence)
  for arg in "$@"; do
    case "$arg" in --source|--source-identity) exit 8 ;; esac
  done
  : > fenced
  if [ -f transient-startup-fence ] && [ ! -f transient-startup-fence-seen ]; then
    : > transient-startup-fence-seen
    printf '%s\n' 'agent_fence_unproven: fixture Guest temporarily unavailable' >&2
    exit 1
  fi
  if [ -f unproven-fence-fixture ]; then
    printf '%s\n' 'agent_fence_unproven: fixture has no durable drain receipt' >&2
    exit 1
  fi
  exit 0 ;;
agent-checkpoint) printf '%s\n' '{"ManifestDigest":"fixture-clean","Paths":[]}'; exit 0 ;;
agent-session) shift ;;
*) exec ./runner "$@" ;;
esac
trap 'status=$?; if [ "$status" -gt 1 ]; then printf "exit=%s\n" "$status" > agent-runner-error; fi' EXIT
ref= base= key= out= qfd= task= agent= lease= epoch= incarnation=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --quota-control-fd=3) qfd=3; shift; continue ;;
    --quota-task) task=$2 ;;
    --quota-lease) lease=$2 ;;
    --quota-epoch) epoch=$2 ;;
    --quota-incarnation) incarnation=$2 ;;
    --agent) agent=$2 ;;
    --target-ref) ref=$2 ;;
    --base-oid) base=$2 ;;
    --physical-key) key=$2 ;;
    --output) out=$2 ;;
  esac
  shift 2
done
read -r physical < project-physical-key
[ "$ref" = refs/heads/main ] && [ -n "$base" ] && [ "$key" = "$physical" ] || exit 9
printf '{"PhysicalKey":"%s","TargetRef":"%s","BaseOID":"%s","ManifestDigest":"fixture-clean"}\n' "$key" "$ref" "$base" > "$out/copy-ready.json"
read -r start
case "$start" in
  *'"type":"start"'*'"id":1'*'"helper":"opencode"'*'"source":"sous"'*)
    [ -f quota-fixture ] || exit 2
    printf '%s\n' '{"version":1,"type":"ready","id":1,"payload":{"session_id":"other-pool-session"}}'
    read -r prompt
    case "$prompt" in *'"type":"prompt"'*'Use the second fixture pool'*) ;; *) exit 3 ;; esac
    printf '%s\n' '{"version":1,"type":"model_request","id":1,"payload":{"prompt_id":2,"path":"/v1/chat/completions","body":"{\"model\":\"scripted-helper\",\"messages\":[{\"role\":\"user\",\"content\":\"Report status\"}]}"}}'
    read -r model
    case "$model" in *'"type":"model_reply"'*'"status":200'*) ;; *) exit 4 ;; esac
    printf '%s\n' '{"version":1,"type":"turn_end","id":2,"payload":{"outcome":"normal_end","stop_reason":"end_turn","summary":"No edits","evidence":"acp_response"}}'
    read -r stop
    case "$stop" in *'"type":"control"'*'"id":3'*'"action":"stop"'*) ;; *) exit 5 ;; esac
    printf '%s\n' '{"ManifestDigest":"fixture-clean","Paths":[]}' > "$out/copy-checkpoint.json"
    printf '%s\n' '{"directory":"sous-result-abcdefghijkl","changes":0}' > "$out/copy-result.json"
    printf '%s\n' '{"version":1,"type":"control_result","id":3,"payload":{"drained":true}}'
    exit 0 ;;
  *'"type":"start"'*'"id":1'*'"helper":"codex"'*'"source":"sous"'*) ;;
  *) exit 2 ;;
esac
if [ -f pre-ready-loss-fixture ]; then exit 1; fi
session=private-fixture-session
if [ -f interrupted ]; then session=recovered-fixture-session; fi
printf '{"version":1,"type":"ready","id":1,"payload":{"session_id":"%s"}}\n' "$session"
read -r prompt
case "$prompt" in *'"type":"prompt"'*'"id":2'*) ;; *) exit 3 ;; esac
if [ -f interrupted ]; then
  printf '%s\n' "$prompt" > recovery-prompt.json
else
  printf '%s\n' "$prompt" > initial-prompt.json
  if [ -f restart-fixture ]; then
    : > interrupted
    read -r shutdown || exit 0
    exit 0
  fi
  if [ -f recover-fixture ]; then
    n=0
    while [ ! -f interrupt-now ]; do
      [ "$n" -lt 100 ] || exit 10
      n=$((n+1))
      sleep 0.05
    done
    : > interrupted
    exit 0
  fi
fi
if [ -f unproven-fence-fixture ]; then exit 0; fi
if [ -f model-protocol-fixture ]; then
  printf '%s\n' '{"version":1,"type":"model_request","id":1,"payload":{"prompt_id":2,"path":"/v1/responses","body":"{\"input\":\"Report fixture status\"}"}}'
  read -r model
  case "$model" in *'example-secret'*|*'upstream-id'*|*'/private/provider-path'*) exit 21 ;; esac
  case "$model" in *'"type":"model_reply"'*'"status":502'*'model_protocol_mismatch'*) ;; *) exit 22 ;; esac
  # ACP prompt failure closes the private wire without a turn_end.
  exit 0
fi
printf '%s\n' '{"version":1,"type":"model_request","id":1,"payload":{"prompt_id":2,"path":"/v1/chat/completions","body":"{\"model\":\"scripted-helper\",\"messages\":[{\"role\":\"user\",\"content\":\"Report fixture status\"}]}"}}'
read -r model
if [ -f quota-continue-fixture ] || [ -f quota-fail-fixture ]; then
  [ "$qfd" = 3 ] && [ -n "$task" ] && [ -n "$lease" ] && [ "$incarnation" = 1 ] || exit 13
  printf 'open\n' >> quota-openings
  case "$model" in *'"type":"model_reply"'*'"status":429'*) ;; *) exit 14 ;; esac
  printf '%s\n' '{"version":1,"type":"turn_end","id":2,"payload":{"outcome":"normal_end","stop_reason":"end_turn","summary":"Fixture throttled","evidence":"acp_response"}}'
  read -r pause <&3
  binding=$(printf '{"task_id":"%s","agent_id":"%s","lease_id":"%s","runtime_epoch":%s,"incarnation":%s}' "$task" "$agent" "$lease" "$epoch" "$incarnation")
  case "$pause" in *'"action":"quiesce"'*"$binding"*) ;; *) exit 15 ;; esac
  printf '%s\n' "$pause" > quota-request
  n=0
  while [ ! -f quota-release ]; do
    [ "$n" -lt 100 ] || exit 16
    n=$((n+1))
    sleep 0.05
  done
  if [ -f quota-fail-fixture ]; then
    printf '%s\n' '{"version":1,"code":"quota_unproven"}' >&3
    exit 0
  fi
  receipt=$(printf '{"binding":%s,"id":"fixture-quiescence","seq":1}' "$binding")
  printf '{"version":1,"receipt":%s}\n' "$receipt" >&3
  read -r resume <&3
  case "$resume" in *'"action":"continue"'*"$receipt"*'"next_lease_id":'*) ;; *) exit 17 ;; esac
  printf '%s\n' "$resume" >> quota-continued
  printf '%s\n' '{"version":1}' >&3
  read -r prompt
  case "$prompt" in *'"type":"prompt"'*'"id":3'*'模型额度已恢复'*) ;; *) exit 18 ;; esac
  printf '%s\n' '{"version":1,"type":"turn_end","id":3,"payload":{"outcome":"normal_end","stop_reason":"end_turn","summary":"No edits","evidence":"acp_response"}}'
  read -r stop
  case "$stop" in *'"type":"control"'*'"id":4'*'"action":"stop"'*) ;; *) exit 19 ;; esac
  printf '%s\n' '{"ManifestDigest":"fixture-clean","Paths":[]}' > "$out/copy-checkpoint.json"
  printf '%s\n' '{"directory":"sous-result-abcdefghijkl","changes":0}' > "$out/copy-result.json"
  printf '%s\n' '{"version":1,"type":"control_result","id":4,"payload":{"drained":true}}'
  exit 0
fi
if [ -f quota-fixture ]; then
  case "$model" in *'"type":"model_reply"'*'"status":429'*) ;; *) exit 11 ;; esac
  printf '%s\n' '{"version":1,"type":"turn_end","id":2,"payload":{"outcome":"normal_end","stop_reason":"end_turn","summary":"Fixture throttled","evidence":"acp_response"}}'
  read -r unexpected && exit 12
  exit 0
fi
case "$model" in *'"type":"model_reply"'*'"status":200'*) ;; *) exit 4 ;; esac
if [ -f verify-fail-fixture ] || [ -f verify-exit1-fixture ]; then
  code=127 diag=verification_command_not_found
  if [ -f verify-exit1-fixture ]; then code=1 diag=verification_failed; fi
  printf '%s\n' '{"version":1,"type":"turn_end","id":2,"payload":{"outcome":"normal_end","stop_reason":"end_turn","evidence":"acp_response"}}'
  read -r stop
  case "$stop" in *'"type":"control"'*'"id":3'*'"action":"stop"'*) ;; *) exit 5 ;; esac
  printf '%s\n' '{"ManifestDigest":"fixture-clean","Paths":[]}' > "$out/copy-checkpoint.json"
  printf '{"directory":"sous-result-abcdefghijkl","changes":0,"baseline_exit":%s,"verify_exit":%s}\n' "$code" "$code" > "$out/copy-result.json"
  printf '%s\n' 'private /fixture/path secret-value' "sous-diag $diag" >&2
  printf '%s\n' '{"version":1,"type":"control_result","id":3,"payload":{"drained":true}}'
  exit 0
fi
deadline=$((($(date +%s) + 60) * 1000))
printf '{"version":1,"type":"mcp_call","id":2,"payload":{"prompt_id":2,"call":{"name":"ask","arguments":{"request_id":"fixture-ask","question":"Continue?","wait":true,"deadline":%s,"on_expire":"close"}}}}\n' "$deadline"
read -r answer
receipt='{"version":1,"type":"mcp_returned","id":0,"payload":{"prompt_id":2,"call_id":2,"request_id":"fixture-ask","evidence":"acp_tool_result"}}'
case "$answer" in
  *'"type":"mcp_result"'*'"id":2'*'fixture answer'*)
    if [ ! -f late-fixture ]; then printf '%s\n' "$receipt"; fi
    ;;
  *'"type":"control"'*'"id":3'*'"action":"cancel"'*)
    printf '%s\n' '{"version":1,"type":"control_result","id":3,"payload":{"drained":false,"code":"drain_unproven"}}'
    read -r stop
    case "$stop" in *'"type":"control"'*'"id":4'*'"action":"stop"'*) ;; *) exit 6 ;; esac
    printf '%s\n' '{"version":1,"type":"control_result","id":4,"payload":{"drained":false,"code":"drain_unproven"}}'
    exit 0 ;;
  *) exit 7 ;;
esac
printf '%s\n' '{"version":1,"type":"turn_end","id":2,"payload":{"outcome":"normal_end","stop_reason":"end_turn","summary":"No edits","evidence":"acp_response"}}'
read -r stop
case "$stop" in *'"type":"control"'*'"id":3'*'"action":"stop"'*) ;; *) exit 5 ;; esac
if [ -f late-fixture ]; then printf '%s\n' "$receipt"; fi
printf '%s\n' '{"ManifestDigest":"fixture-clean","Paths":[]}' > "$out/copy-checkpoint.json"
printf '%s\n' '{"directory":"sous-result-abcdefghijkl","changes":0}' > "$out/copy-result.json"
printf '%s\n' '{"version":1,"type":"control_result","id":3,"payload":{"drained":true}}'
`
	if err := os.WriteFile(path, []byte(fixture), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.Runner = path
	return cfg
}
