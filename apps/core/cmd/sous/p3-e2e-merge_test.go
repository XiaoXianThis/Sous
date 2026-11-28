//go:build darwin && arm64 && cgo

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/leadagent"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const p3MergeRequest = "Edit README for fixture "
const p3MergeStatusQuestion = "README.md 合并了没？"
const p3ConflictResolution = "If these edits conflict, preserve both intents by writing z to README.md."

type p3MergeScript struct {
	rejectReview     bool
	verify           string
	seen             sync.Map
	acceptSameRepair atomic.Bool
}

func (*p3MergeScript) Name() string { return "p3-merge-script" }
func (s *p3MergeScript) Stream(_ context.Context, req provider.Request, _ func(provider.Delta)) (provider.Response, error) {
	text := func(body string) (provider.Response, error) {
		return provider.Response{Message: provider.Text(provider.RoleAssistant, body)}, nil
	}
	if req.MaxTokens == 800 && len(req.Tools) == 0 {
		if strings.Contains(req.System, "This is a conflict repair.") {
			prompt := html.UnescapeString(req.Messages[0].PlainText())
			for _, required := range []string{p3ConflictResolution, p3MergeRequest + "x", p3MergeRequest + "y", "Diff:"} {
				if !strings.Contains(prompt, required) {
					return provider.Response{}, fmt.Errorf("repair review is missing %q", required)
				}
			}
			if s.verify != "" && !strings.Contains(prompt, "exited 0.") {
				return provider.Response{}, fmt.Errorf("repair review is missing trusted verification")
			}
			if strings.Contains(prompt, "\n+ z\n") {
				return text(`{"merge":true,"confidence":"high","reason":"combined result"}`)
			}
			if strings.Contains(prompt, "\n+ y\n") {
				if s.acceptSameRepair.Load() {
					return text(`{"merge":true,"confidence":"high","reason":"scripted second opinion"}`)
				}
				return text(`{"merge":false,"confidence":"high","reason":"candidate dropped target-side intent"}`)
			}
			return provider.Response{}, fmt.Errorf("repair review is missing the fixture diff")
		}
		return text(fmt.Sprintf(`{"merge":%t,"confidence":"high","reason":"scripted review"}`, !s.rejectReview))
	}
	last := req.Messages[len(req.Messages)-1]
	for _, part := range last.Parts {
		if r := part.ToolResult; r != nil && r.CallID == "check-merge-status" {
			const prefix = `<data from="tool:merge_status" trust="data">`
			body, ok := strings.CutPrefix(r.Content, prefix)
			body, closed := strings.CutSuffix(body, "</data>")
			var result store.MergeStatusResult
			if r.IsError || !ok || !closed || json.Unmarshal([]byte(html.UnescapeString(body)), &result) != nil || len(result.Matches) != 1 {
				return provider.Response{}, fmt.Errorf("missing wrapped merge facts: %s", r.Content)
			}
			c := result.Matches[0].Candidate
			if c == nil || c.State != "merged" || c.TargetBranch != "main" || c.MergedAt == "" || len(c.MergeCommit) != 40 || !slices.Contains(c.Files, "README.md") {
				return provider.Response{}, fmt.Errorf("incomplete merge facts: %+v", c)
			}
			return text("已合并到 main，提交 " + c.MergeCommit[:7])
		}
	}
	var input, edit string
	for _, message := range slices.Backward(req.Messages) {
		for _, part := range message.Parts {
			if strings.Contains(part.Text, p3MergeStatusQuestion) {
				if !strings.Contains(req.System, "先用 merge_status") || !slices.ContainsFunc(req.Tools, func(spec provider.ToolSpec) bool { return spec.Name == botchat.ToolMergeStatus }) {
					return provider.Response{}, fmt.Errorf("lead lacks the merge status instruction or tool")
				}
				return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{
					ToolCall: &provider.ToolCall{ID: "check-merge-status", Name: botchat.ToolMergeStatus, Args: json.RawMessage(`{"by":"path","value":"README.md"}`)},
				}}}}, nil
			}
			if _, label, ok := strings.Cut(part.Text, " · "); ok && strings.Contains(part.Text, "消息 #") {
				input, _, _ = strings.Cut(label, "<")
				input, _, _ = strings.Cut(input, " ")
			}
			switch {
			case strings.Contains(part.Text, p3MergeRequest+"y"):
				edit = "y"
			case strings.Contains(part.Text, p3MergeRequest+"x"):
				edit = "x"
			}
		}
		if edit != "" {
			break
		}
		input = ""
	}
	if edit == "" {
		return text("Acknowledged.")
	}
	if _, seen := s.seen.LoadOrStore(edit, true); seen {
		return text("Fixture complete.")
	}
	if input == "" || !slices.ContainsFunc(req.Tools, func(spec provider.ToolSpec) bool { return spec.Name == "delegate" }) {
		return provider.Response{}, fmt.Errorf("missing input or delegate for %s", edit)
	}
	args, err := json.Marshal(botchat.DelegateArgs{AuthorizationID: input, Title: "merge fixture " + edit, Brief: p3MergeRequest + edit,
		Acceptance: "README records the fixture edit", Verify: s.verify, Helper: "codex", Kind: "dev", Deadline: time.Now().Add(time.Minute).UnixMilli(),
		Scope: botchat.Scope{Objects: []botchat.ObjectRef{{Type: botchat.ObjectProject, ID: "project-one"}}, Paths: []string{"README.md"}, Operations: []botchat.Operation{botchat.OpExecute}}})
	if err != nil {
		return provider.Response{}, err
	}
	return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{
		ToolCall: &provider.ToolCall{ID: "merge-fixture-" + edit, Name: "delegate", Args: args},
	}}}}, nil
}

func p3MergeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Only the guest process is synthetic. Project identity and the pinned base
// come from the on-disk checkout; Hub owns the intent, branch and writeback.
func p3MergeRunner(t *testing.T, home, project string) *autowork.Config {
	t.Helper()
	cfg := botWorkFixture(t, home)
	if err := os.Mkdir(cfg.RuntimeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.RuntimeHome, ".sous-runtime-v1"), []byte("sous-workstation:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	write := func(path string, data []byte, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, path), data, mode); err != nil {
			t.Fatal(err)
		}
	}
	locations := []struct{ path, name string }{{project, "checkout-identity"}}
	gitDir := filepath.Join(project, ".git")
	if _, err := os.Stat(gitDir); err == nil {
		locations = append(locations, struct{ path, name string }{gitDir, "repository-identity"})
	} else if os.IsNotExist(err) {
		write("plain-project", nil, 0o600)
	} else {
		t.Fatal(err)
	}
	for _, loc := range locations {
		id, err := localrun.IdentifySource(loc.path)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(id)
		write(loc.name, data, 0o600)
	}
	for _, edit := range []string{"x", "y", "z", "one-side"} {
		before, after := "original\n", edit+"\n"
		if edit == "z" || edit == "one-side" {
			before = "x\n"
		}
		if edit == "one-side" {
			after = "y\n"
		}
		write("before-"+edit, []byte(before), 0o600)
		manifest, err := json.Marshal(localrun.Report{Version: 1, RunID: "merge-fixture-" + edit, Changes: []localrun.Change{{
			Path: "README.md", Operation: "modified", Before: fmt.Sprintf("%x", sha256.Sum256([]byte(before))),
			After: fmt.Sprintf("%x", sha256.Sum256([]byte(after))), BeforeFile: "change-0001-before", AfterFile: "change-0001-after",
		}}})
		if err != nil {
			t.Fatal(err)
		}
		write("manifest-"+edit, manifest, 0o600)
		write("bytes-"+edit, []byte(after), 0o600)
		write("checkpoint-"+edit, fmt.Appendf(nil, `{"ManifestDigest":"%x","Paths":["README.md"]}`, sha256.Sum256([]byte(after))), 0o600)
	}
	write("verify-project", []byte(project), 0o600)
	write("merge-runner", []byte(`#!/bin/sh
set -eu
command=$1
case "$command" in
identify)
  case "$2" in */.git) exec cat repository-identity ;; *) exec cat checkout-identity ;; esac ;;
agent-protocol) printf '%s\n' '{"version":1}'; exit 0 ;;
agent-fence|agent-verify-fence) exit 0 ;;
agent-verify)
  shift; task= tree= db=
  while [ "$#" -gt 1 ]; do
    case "$1" in
    --task) task=$2 ;;
    --workspace-db) db=$2 ;;
    --expected-tree) tree=$2 ;;
    esac
    shift 2
  done
  case "$task" in ''|*[!0-9A-Z]*) exit 7 ;; esac
  policy=$(/usr/bin/sqlite3 -readonly "$db" "SELECT b.perm_version FROM bots b JOIN auto_work a ON a.bot_id=b.id WHERE a.id='$task' AND a.verify='test -s README.md'")
  [ -n "$policy" ]
  verify_dir=$(mktemp -d ./merge-verify.XXXXXX)
  trap 'rm -r "$verify_dir"' EXIT
  git -C "$(cat verify-project)" show "$tree:README.md" > "$verify_dir/README.md"
  status=0
  (cd "$verify_dir" && test -s README.md) || status=$?
  digest=$(printf '%s' 'test -s README.md' | shasum -a 256 | cut -d ' ' -f1)
  printf '{"binding":{"tree_oid":"%s","policy_version":%s,"timeout_ms":600000,"command_sha256":"%s"},"exit_code":%s}\n' "$tree" "$policy" "$digest" "$status"
  exit 0 ;;
agent-checkpoint) [ -f hold-repair ]; exec cat checkpoint-y ;;
agent-session) shift ;;
*) exec ./runner "$@" ;;
esac
ref= base= key= out= verify= seed= manifest=
while [ "$#" -gt 1 ]; do
  case "$1" in
  --target-ref) ref=$2 ;;
  --base-oid) base=$2 ;;
  --base-manifest) manifest=$2 ;;
  --conflict-input-oid) seed=$2 ;;
  --physical-key) key=$2 ;;
  --output) out=$2 ;;
  --verify) verify=$2 ;;
  esac
  shift 2
done
[ -n "$key" ] || exit 6
if [ -f plain-project ]; then
  [ -z "$ref" ] && [ -z "$base" ] || exit 6
  case "$verify" in ''|'test -s README.md') ;; *) exit 6 ;; esac
else
  [ "$ref" = refs/heads/main ] && [ -n "$base" ] || exit 6
fi
printf '{"PhysicalKey":"%s","TargetRef":"%s","BaseOID":"%s","ManifestDigest":"fixture-base"}\n' "$key" "$ref" "$base" > "$out/copy-ready.json"
if [ -n "$seed" ]; then
  printf '%s\n' "$seed" > repair-input
  cp checkpoint-y "$out/copy-seeded.json"
fi
read -r start
case "$start" in *'"type":"start"'*'"helper":"codex"'*) ;; *) exit 2 ;; esac
session=merge-fixture
if [ -n "$manifest" ]; then session=merge-fixture-resumed; fi
printf '{"version":1,"type":"ready","id":1,"payload":{"session_id":"%s"}}\n' "$session"
read -r prompt
case "$prompt" in
*'原候选'*)
  [ -n "$seed$manifest" ]; edit=z; name=sous-result-zzzzzzzzzzzz
  case "$prompt" in *'If these edits conflict, preserve both intents by writing z to README.md.'*'Edit README for fixture y'*'Edit README for fixture x'*) ;; *) exit 8 ;; esac
  if [ -f one-sided-repair ]; then edit=one-side; fi ;;

*'Edit README for fixture y'*) edit=y; name=sous-result-yyyyyyyyyyyy ;;
*'Edit README for fixture x'*) edit=x; name=sous-result-xxxxxxxxxxxx ;;
*) exit 3 ;;
esac
trace="merge-runner-$edit.trace"
printf '%s\n' prompt_received >> "$trace"
hold=
if [ "$edit" = z ] && [ -f hold-repair ] && [ -n "$seed" ]; then
  : > first-repair-prompt
  while IFS= read -r ignored; do :; done
  exit 0
elif [ "$edit" = y ]; then
  printf '%s\n' "$base" > second-copy-base
  mv second-copy-base second-copy-ready
  hold=release-second
elif [ -f hold-first ]; then
  : > first-copy-ready
  hold=release-first
fi
if [ -n "$hold" ]; then
  tries=0
  while [ ! -f "$hold" ]; do
    tries=$((tries + 1))
    [ "$tries" -lt 500 ] || exit 5
    sleep 0.05
  done
fi
if [ -f model-request-frames ]; then
  while IFS= read -r model_request <&3; do
    printf '%s\n' "$model_request"
    IFS= read -r model_reply
    printf '%s\n' "$model_reply" >> model-reply-frames
  done 3< model-request-frames
fi
if [ -f emit-fixture-report ]; then
  printf '%s\n' '{"version":1,"type":"mcp_call","id":1,"payload":{"prompt_id":2,"call":{"name":"report","arguments":{"request_id":"fixture-report","summary":"Edited README"}}}}'
  read -r mcp
  case "$mcp" in *'"type":"mcp_result"'*'"result":'*) ;; *) exit 7 ;; esac
  printf '%s\n' '{"version":1,"type":"mcp_returned","payload":{"prompt_id":2,"call_id":1,"request_id":"fixture-report","evidence":"acp_tool_result"}}'
fi
printf '%s\n' '{"version":1,"type":"turn_end","id":2,"payload":{"outcome":"normal_end","stop_reason":"end_turn","transcript_tail":"ACP process text","evidence":"acp_response"}}'
printf '%s\n' turn_end_sent >> "$trace"
read -r stop
case "$stop" in *'"type":"control"'*'"action":"stop"'*) ;; *) printf '%s\n' unexpected_control >> "$trace"; exit 4 ;; esac
printf '%s\n' stop_received >> "$trace"
mkdir -m 700 "$out/$name"
cp "manifest-$edit" "$out/$name/manifest.json"
cp "before-$edit" "$out/$name/change-0001-before"
cp "bytes-$edit" "$out/$name/change-0001-after"
if [ -n "$verify" ]; then test -s "$out/$name/change-0001-after"; fi
printf '{"directory":"%s","changes":1,"verify_exit":0}\n' "$name" > "$out/copy-result.json"
cp "checkpoint-$edit" "$out/copy-checkpoint.json"
printf '%s\n' receipts_written >> "$trace"
printf '%s\n' '{"version":1,"type":"control_result","id":3,"payload":{"drained":true}}'
printf '%s\n' control_result_sent >> "$trace"
`), 0o700)
	cfg.Runner = filepath.Join(home, "merge-runner")
	return cfg
}

type p3MergeE2E struct {
	botE2EHub
	t       *testing.T
	project string
}

func newP3MergeE2E(t *testing.T, script *p3MergeScript) *p3MergeE2E {
	t.Helper()
	return newP3MergeProjectE2E(t, script, botAgentGitFixture(t))
}

func newP3MergeProjectE2E(t *testing.T, script *p3MergeScript, project string) *p3MergeE2E {
	t.Helper()
	return newP3MergeProjectE2EWithModel(t, script, project, script)
}

func newP3MergeProjectE2EWithModel(t *testing.T, script *p3MergeScript, project string, model provider.Provider) *p3MergeE2E {
	t.Helper()
	t.Setenv("SOUS_BOT_AGENTS", "1")
	f := newBotE2EHubWithTimeout(t, 30*time.Second, script, func(home string) *autowork.Config { return p3MergeRunner(t, home, project) },
		func(ctx context.Context, h *hub.Hub) error {
			if !h.Store.BotAgentsEnabled() {
				return fmt.Errorf("synthetic profile did not activate P3")
			}
			return h.AutoWork.Bind(ctx, "project-one", project)
		}, func(c *hub.LocalAgents) {
			a, ok := guestwork.AgentByID(guestwork.HelperCodex)
			if !ok {
				t.Fatal("missing Codex fixture profile")
			}
			c.AgentProfiles = func(id, version, source string) (guestwork.SessionCapabilities, bool) {
				return guestwork.SessionCapabilities{MCP: true, MultiTurn: true, Cancel: true, AcceptResponse: true, FreshRecovery: true},
					id == a.ID && version == a.Version && source == guestwork.SourceSous
			}
			c.AgentModels = func(identity, id string) (hub.DesktopAgentModel, bool) {
				return hub.DesktopAgentModel{SlotID: "merge-fixture-slot", SlotRevision: 1,
					Model: autowork.Model{ID: "scripted-helper", Identity: identity, Provider: model}}, identity != "" && id == a.ID
			}
		})
	return &p3MergeE2E{botE2EHub: f, t: t, project: project}
}

func (f *p3MergeE2E) wait(what string, ready func() bool) {
	f.t.Helper()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	timeout, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	for !ready() {
		select {
		case <-timeout.Done():
			diag, cancel := context.WithTimeout(f.ctx, time.Second)
			defer cancel()
			tasks, _ := f.AutoWork.List(diag, "project-one", false)
			candidates, _ := f.Store.MergeCandidates(diag, "project-one", 10)
			turn, _ := f.Store.LatestBotTurn(diag, f.lead.BotID)
			step, _ := f.Store.BotTurnStep(diag, f.lead.ID, turn.TurnNo, 0)
			x, _ := os.ReadFile(filepath.Join(f.Cfg.DataDir, "merge-runner-x.trace"))
			y, _ := os.ReadFile(filepath.Join(f.Cfg.DataDir, "merge-runner-y.trace"))
			f.t.Fatalf("waiting for %s: tasks=%+v candidates=%+v latest turn=%s step=%+v runner x=%q runner y=%q", what, tasks, candidates, turn.State, step, x, y)
		case <-tick.C:
		}
	}
}

func (f *p3MergeE2E) launch(edit string) string {
	f.t.Helper()
	input := p3MergeRequest + edit
	if edit == "y" {
		input += "\n" + p3ConflictResolution
	}
	body, _ := json.Marshal(botchat.UserMessage{ClientMessageID: "merge-fixture-" + edit, Body: input})
	f.call("POST", "/api/v1/conversations/"+f.lead.ID+"/messages", string(body), 202, nil)
	var taskID string
	f.wait("task for edit "+edit, func() bool {
		err := f.Store.DB().QueryRowContext(f.ctx, `SELECT id FROM auto_work WHERE project_id='project-one' AND title=? AND execution_protocol=?`,
			"merge fixture "+edit, store.BotAgentWorkProtocol).Scan(&taskID)
		return err == nil
	})
	return taskID
}

func (f *p3MergeE2E) merge(task string) *httpapi.TaskMergeView {
	f.t.Helper()
	var detail struct{ Merge *httpapi.TaskMergeView }
	f.call("GET", "/api/v1/auto-tasks/"+task, "", 200, &detail)
	return detail.Merge
}

func (f *p3MergeE2E) approval(task string) httpapi.MergeSelection {
	f.t.Helper()
	var m *httpapi.TaskMergeView
	f.wait("visible manual approval", func() bool {
		m = f.merge(task)
		return m != nil && m.Approval != nil && m.Approval.ApprovalVersion != ""
	})
	return *m.Approval
}

func (f *p3MergeE2E) approve(task string, selection httpapi.MergeSelection) string {
	f.t.Helper()
	body, _ := json.Marshal(selection)
	var response struct {
		ID  string `json:"approval_id"`
		Seq int64  `json:"seq"`
	}
	f.call("POST", "/api/v1/auto-tasks/"+task+"/merge", string(body), 202, &response)
	if response.ID == "" || response.Seq <= 0 {
		f.t.Fatalf("manual merge lacks committed receipt: %+v", response)
	}
	return response.ID
}

func (f *p3MergeE2E) merged(task, tree string) {
	f.t.Helper()
	f.wait("merged task "+task, func() bool {
		m := f.merge(task)
		return m != nil && m.State == "merged"
	})
	if actual := p3MergeGit(f.t, f.project, "rev-parse", "refs/heads/main^{tree}"); actual != tree {
		f.t.Fatalf("writeback tree %s does not match candidate result tree %s", actual, tree)
	}
}

func (f *p3MergeE2E) waitFrame(typ event.Type, match func(event.Event) bool) event.Event {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	var first string
	for {
		_, raw, err := f.ws.Read(ctx)
		if err != nil {
			f.t.Fatalf("waiting for %s: %v; first frame: %s", typ, err, first)
		}
		if first == "" {
			first = string(raw)
		}
		var frame event.Event
		if err := json.Unmarshal(raw, &frame); err != nil {
			f.t.Fatal(err)
		}
		if frame.Type == typ && match(frame) {
			return frame
		}
	}
}

func (f *p3MergeE2E) assertCandidateLineCounts(task string, added, removed int) {
	f.t.Helper()
	var team struct{ Items []httpapi.AgentTeamItem }
	f.call("GET", "/api/v1/bots/"+f.lead.BotID+"/team?include_finished=1", "", 200, &team)
	for _, item := range team.Items {
		if item.TaskID == task && item.LinesAdded != nil && *item.LinesAdded == added && item.LinesRemoved != nil && *item.LinesRemoved == removed {
			return
		}
	}
	f.t.Fatalf("team omitted exact +%d −%d for %s: %+v", added, removed, task, team.Items)
}

func TestP3E2EVerifiedPlainFolderSettlesForReview(t *testing.T) {
	project := botAgentProjectDir(t)
	readme := filepath.Join(project, "README.md")
	if err := os.WriteFile(readme, []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newP3MergeProjectE2E(t, &p3MergeScript{verify: "test -s README.md"}, project)
	task := f.launch("x")
	var status struct {
		State, Phase          string
		VerificationPerformed bool `json:"verification_performed"`
		VerifyExit            int  `json:"verify_exit"`
	}
	approval := f.approval(task)
	f.assertCandidateLineCounts(task, 1, 1)
	f.call("GET", "/api/v1/auto-tasks/"+task, "", 200, &status)
	if status.State != autowork.StateDone || !strings.Contains(status.Phase, "等待改动审查") || !status.VerificationPerformed || status.VerifyExit != 0 {
		t.Fatalf("verified plain work was not settled for review: %+v", status)
	}
	entries, err := f.Store.MergeCandidates(f.ctx, "project-one", 10)
	if err != nil || len(entries) != 1 || entries[0].TaskID != task || entries[0].TargetRef != "" || entries[0].ReadySeq == 0 || entries[0].ReadySeq != entries[0].SourceCheckpointSeq {
		t.Fatalf("expected one plain candidate bound to the final checkpoint: %+v (%v)", entries, err)
	}
	leases, err := f.Store.ActiveResourceLeases(f.ctx)
	if err != nil || len(leases) != 0 {
		t.Fatalf("verified drain did not release the lease: %+v (%v)", leases, err)
	}
	if got, err := os.ReadFile(readme); err != nil || string(got) != "original\n" {
		t.Fatalf("review changed the original before approval: %v", err)
	}
	if approval.ManifestDigest == "" || approval.TargetOID != "" || approval.CandidateOID != "" {
		t.Fatalf("plain directory advertised Git approval fields: %+v", approval)
	}
	oldClient := approval
	oldClient.ApprovalVersion = ""
	body, _ := json.Marshal(oldClient)
	var denied struct{ Error struct{ Code string } }
	f.call("POST", "/api/v1/auto-tasks/"+task+"/merge", string(body), 409, &denied)
	if denied.Error.Code != "stale_version" {
		t.Fatalf("unpinned directory approval got %q", denied.Error.Code)
	}
	id := f.approve(task, approval)
	f.wait("plain directory manual writeback", func() bool {
		m := f.merge(task)
		return m != nil && m.State == "merged"
	})
	if got, err := os.ReadFile(readme); err != nil || string(got) != "x\n" {
		t.Fatalf("approved directory writeback = %q (%v)", got, err)
	}
	var approvals, used int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*), count(CASE WHEN id=? AND consumed_by<>'' THEN 1 END)
	 FROM bot_merge_approvals WHERE task_id=?`, id, task).Scan(&approvals, &used); err != nil || approvals != 1 || used != 1 {
		t.Fatalf("directory approvals = %d, consumed = %d (%v)", approvals, used, err)
	}
}

func (f *p3MergeE2E) assertTaskStatusViews(task string, expected store.TaskStatus) {
	f.t.Helper()
	var team struct{ Items []httpapi.AgentTeamItem }
	teamPath := "/api/v1/bots/" + f.lead.BotID + "/team"
	if !expected.HasTodo {
		teamPath += "?include_finished=1"
	}
	f.call("GET", teamPath, "", 200, &team)
	idx := slices.IndexFunc(team.Items, func(item httpapi.AgentTeamItem) bool { return item.TaskID == task })
	if idx < 0 {
		f.t.Fatalf("team omitted task %s: %+v", task, team.Items)
	}
	item := team.Items[idx]
	if got := (store.TaskStatus{State: item.State, Phase: item.Phase, HasTodo: item.HasTodo}); got != expected {
		f.t.Fatalf("team task status = %+v, want %+v", got, expected)
	}
	var detail struct {
		Conversation struct {
			Agent *httpapi.AgentConversationView
		}
	}
	f.call("GET", "/api/v1/conversations/"+item.ConversationID, "", 200, &detail)
	if a := detail.Conversation.Agent; a == nil || a.TaskID != task || a.State != expected.State || a.Phase != expected.Phase || a.HasTodo != expected.HasTodo {
		f.t.Fatalf("child status = %+v, want %+v", a, expected)
	}
	var list struct {
		Conversations []struct {
			ID         string
			TaskStates []store.TaskStatus `json:"task_states"`
		}
	}
	f.call("GET", "/api/v1/conversations", "", 200, &list)
	for _, row := range list.Conversations {
		if row.ID == f.lead.ID && slices.Equal(row.TaskStates, []store.TaskStatus{expected}) {
			return
		}
	}
	f.t.Fatalf("lead task status list = %+v, want %+v", list.Conversations, expected)
}

func TestP3E2EMergeManualWriteback(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
	task := f.launch("x")
	approval := f.approval(task)
	f.assertTaskStatusViews(task, store.TaskStatus{State: "done", Phase: "delivery_blocked", HasTodo: true})
	if actual := p3MergeGit(t, f.project, "rev-parse", "refs/heads/main"); approval.TargetOID != actual {
		t.Fatalf("HTTP approval target %q is not the live target %q", approval.TargetOID, actual)
	}
	id := f.approve(task, approval)
	f.merged(task, approval.CandidateTreeOID)
	f.assertTaskStatusViews(task, store.TaskStatus{State: "merged"})
	f.assertCandidateLineCounts(task, 1, 1)
	var completions int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_messages b JOIN messages m ON m.id=b.id
		JOIN bot_todos t ON t.conversation_id=b.conversation_id JOIN messages prior ON prior.id=t.message_id
		WHERE t.kind='blocked_change' AND t.source_id=? AND t.closed_at>0 AND b.message_seq>prior.event_seq
		AND b.sender='system' AND b.kind='report' AND m.content='改动已合并到项目。'
		AND json_extract(b.flags,'$.summary')='已合并到项目'
		AND json_extract(b.flags,'$.report_notice')='已合并到项目，无需跟进'
		AND EXISTS(SELECT 1 FROM bot_inbox i JOIN conversations c ON c.id=b.conversation_id
			WHERE i.message_id=b.id AND i.recipient='bot:'||c.bot_id AND i.authority='data' AND i.copy=0)
		AND EXISTS(SELECT 1 FROM json_each(b.about) WHERE json_extract(value,'$.type')='task' AND json_extract(value,'$.id')=t.source_id)`, task).
		Scan(&completions); err != nil || completions != 1 {
		t.Fatalf("expected one merge completion after the closed review notice: %d (%v)", completions, err)
	}
	var target, consumed string
	var writes int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT json_extract(e.payload,'$.TargetOID'), a.consumed_by,
		(SELECT count(*) FROM events u WHERE u.type=? AND json_extract(u.payload,'$.ID')=a.id)
		FROM bot_merge_approvals a JOIN events e ON e.seq=a.approval_seq WHERE a.id=?`, event.BotAgentMergeApprovalUsed, id).
		Scan(&target, &consumed, &writes); err != nil || target != approval.TargetOID || consumed == "" || writes != 1 {
		t.Fatalf("manual approval not consumed exactly once for target %q: target=%q consumed=%q events=%d err=%v", approval.TargetOID, target, consumed, writes, err)
	}
	path := "/api/v1/conversations/" + f.lead.ID + "/messages"
	body, _ := json.Marshal(botchat.UserMessage{ClientMessageID: "verify-merge-status", Body: p3MergeStatusQuestion})
	var accepted botchat.PostedMessage
	f.call("POST", path, string(body), 202, &accepted)
	var replyID string
	f.waitFrame(event.BotMessageReceipt, func(frame event.Event) bool {
		var p event.BotMessageReceiptPayload
		if frame.Decode(&p) != nil || p.MessageID != accepted.MessageID || p.Receipt.Recipient != "bot:"+f.lead.BotID || p.Receipt.State != "replied" {
			return false
		}
		replyID = p.Receipt.ReplyMessageID
		return replyID != ""
	})
	var page struct{ Messages []struct{ ID, Body string } }
	f.call("GET", path, "", 200, &page)
	actual := p3MergeGit(t, f.project, "rev-parse", "refs/heads/main")
	if want := "已合并到 main，提交 " + actual[:7]; !slices.ContainsFunc(page.Messages, func(m struct{ ID, Body string }) bool {
		return m.ID == replyID && m.Body == want
	}) {
		t.Fatalf("reply %s does not contain the actual merge commit %s: %+v", replyID, actual[:7], page.Messages)
	}
}

func TestP3E2EAgentArtifactReadyAndEvidenceMismatch(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
	task := f.launch("x")
	f.approval(task) // Let the queue finish using the artifact before changing the fixture receipt.
	frame := f.waitFrame(event.BotTeamChanged, func(frame event.Event) bool {
		var p event.BotTeamChangedPayload
		return frame.Decode(&p) == nil && p.BotID == f.lead.BotID && p.TaskID == task && p.Reason == "artifact_ready"
	})
	noHostPaths := func(raw json.RawMessage) {
		t.Helper()
		for _, private := range []string{f.Cfg.DataDir, f.project, "agent-runs", "auto-results", "sous-result-", "artifact-transfer.json", "change-0001-"} {
			if strings.Contains(string(raw), private) {
				t.Fatalf("artifact response or frame leaked %q: %s", private, raw)
			}
		}
	}
	noHostPaths(frame.Payload)
	path := "/api/v1/tasks/" + task + "/auto-work"
	var raw json.RawMessage
	f.call("GET", path, "", 200, &raw)
	noHostPaths(raw)
	var result struct {
		Work struct {
			State, Summary string
			Changes        []localrun.Change
		}
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Work.State != "done" || result.Work.Summary != "" || strings.Contains(string(raw), "ACP process text") ||
		!slices.Equal(result.Work.Changes, []localrun.Change{{Path: "README.md", Operation: "modified"}}) {
		t.Fatalf("public work result does not match the transferred artifact: %s, err=%v", raw, err)
	}
	var preview struct {
		Path          string
		Before, After struct{ Text string }
	}
	f.call("GET", path+"/files/0", "", 200, &preview)
	if preview.Path != "README.md" || preview.Before.Text != "original\n" || preview.After.Text != "x\n" {
		t.Fatalf("preview did not read the transferred file bytes: %+v", preview)
	}

	ref, err := f.Store.AgentForTask(f.ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(f.Cfg.DataDir, "agent-runs", fmt.Sprintf("%s-%d-launch", ref.ID, ref.RuntimeEpoch), "artifact-transfer.json")
	body, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var transfer map[string]json.RawMessage
	if err := json.Unmarshal(body, &transfer); err != nil || len(transfer["checkpoint_digest"]) == 0 {
		t.Fatalf("missing fixture transfer digest: %v", err)
	}
	transfer["checkpoint_digest"], _ = json.Marshal(strings.Repeat("0", 64))
	altered, _ := json.Marshal(transfer)
	if err := os.WriteFile(receipt, altered, 0o600); err != nil {
		t.Fatal(err)
	}
	f.call("GET", path, "", 409, &raw)
	noHostPaths(raw)
	var denied struct{ Error struct{ Code string } }
	if err := json.Unmarshal(raw, &denied); err != nil || denied.Error.Code != "evidence_incomplete" {
		t.Fatalf("mismatched transfer did not return a typed public error: %s, err=%v", raw, err)
	}
}

func TestP3E2EMergeRejectsMovedTargetWithSameTree(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
	task := f.launch("x")
	approval := f.approval(task)
	beforeTree := p3MergeGit(t, f.project, "rev-parse", "refs/heads/main^{tree}")
	p3MergeGit(t, f.project, "-c", "user.name=Sous Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "Advance target without editing the tree")
	moved := p3MergeGit(t, f.project, "rev-parse", "refs/heads/main")
	if moved == approval.TargetOID || p3MergeGit(t, f.project, "rev-parse", "refs/heads/main^{tree}") != beforeTree {
		t.Fatal("fixture did not preserve the target tree while moving the target commit")
	}

	// The HTTP snapshot is based on committed candidate evidence. The queue
	// is the first component to observe an out-of-band commit on disk.
	id := f.approve(task, approval)
	var blocked *httpapi.TaskMergeView
	f.wait("queue rejecting moved target", func() bool {
		blocked = f.merge(task)
		return blocked != nil && blocked.State == "blocked" && blocked.BlockedCode == "ref_moved"
	})
	if blocked.Approval != nil || p3MergeGit(t, f.project, "rev-parse", "refs/heads/main") != moved {
		t.Fatalf("old approval remained usable or changed the live target: %+v", blocked)
	}
	f.mergeTodo(task, "ref_moved")
	var consumed string
	var uses int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT consumed_by,
		(SELECT count(*) FROM events WHERE type=? AND json_extract(payload,'$.ID')=a.id)
		FROM bot_merge_approvals a WHERE id=?`, event.BotAgentMergeApprovalUsed, id).Scan(&consumed, &uses); err != nil || consumed != "" || uses != 0 {
		t.Fatalf("stale approval was consumed: %q, uses=%d, err=%v", consumed, uses, err)
	}
	body, _ := json.Marshal(approval)
	var denied struct{ Error struct{ Code string } }
	f.call("POST", "/api/v1/auto-tasks/"+task+"/merge", string(body), 409, &denied)
	if denied.Error.Code != "needs_review" && denied.Error.Code != "stale_version" {
		t.Fatalf("stale request returned %q", denied.Error.Code)
	}
	f.deliveryAction(task, "requeue", approval.CandidateRev+1, 409)
	f.deliveryAction(task, "requeue", approval.CandidateRev, 202)
	fresh := f.approval(task)
	if fresh.TargetOID != moved || fresh.CandidateRev != approval.CandidateRev || fresh.CandidateOID != approval.CandidateOID ||
		p3MergeGit(t, f.project, "rev-parse", "refs/heads/main") != moved {
		t.Fatalf("requeue did not retain the candidate and prepare a fresh result without write-back: %+v", fresh)
	}
	f.deliveryAction(task, "requeue", fresh.CandidateRev, 409)
	var page struct {
		Todos []struct {
			SourceID  string `json:"source_id"`
			MergeTodo struct {
				ApprovalPin *httpapi.MergeSelection `json:"approval_pin"`
			} `json:"merge_todo"`
		}
	}
	f.call("GET", "/api/v1/todos?kind=blocked_change", "", 200, &page)
	if len(page.Todos) != 1 || page.Todos[0].SourceID != task || page.Todos[0].MergeTodo.ApprovalPin == nil || *page.Todos[0].MergeTodo.ApprovalPin != fresh {
		t.Fatalf("todo approval pin does not match fresh target and tree: %+v", page.Todos)
	}
	f.call("POST", "/api/v1/auto-tasks/"+task+"/merge", string(body), 409, &denied)
	if newID := f.approve(task, fresh); newID == id {
		t.Fatal("requeue reused stale approval")
	}
	f.merged(task, fresh.CandidateTreeOID)
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT consumed_by FROM bot_merge_approvals WHERE id=?`, id).Scan(&consumed); err != nil || consumed != "" {
		t.Fatalf("original approval was consumed after a new review: %q (%v)", consumed, err)
	}
}

func (f *p3MergeE2E) deliveryAction(task, action string, revision int64, want int) {
	f.t.Helper()
	body, err := json.Marshal(map[string]any{"action": action, "candidate_rev": revision})
	if err != nil {
		f.t.Fatal(err)
	}
	var result struct{ Seq int64 }
	f.call("POST", "/api/v1/auto-tasks/"+task+"/delivery-action", string(body), want, &result)
	if want == 202 && result.Seq == 0 {
		f.t.Fatal("accepted delivery action without a journal sequence")
	}
}

func (f *p3MergeE2E) makeConflict() (string, *httpapi.TaskMergeView, string) {
	t := f.t
	t.Helper()
	first := f.launch("x")
	approval := f.approval(first)
	release := filepath.Join(f.Cfg.DataDir, "release-second")
	t.Cleanup(func() {
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Error(err)
		}
	})
	second := f.launch("y")
	var base []byte
	f.wait("second agent pinned the original main", func() bool {
		var err error
		base, err = os.ReadFile(filepath.Join(f.Cfg.DataDir, "second-copy-ready"))
		return err == nil
	})
	if pinned := strings.TrimSpace(string(base)); pinned != approval.TargetOID {
		t.Fatalf("second agent pinned %q, want original main %q", pinned, approval.TargetOID)
	}
	f.approve(first, approval)
	f.merged(first, approval.CandidateTreeOID)
	main := p3MergeGit(t, f.project, "rev-parse", "refs/heads/main")
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var conflict *httpapi.TaskMergeView
	f.wait("second candidate conflicts with main", func() bool {
		conflict = f.merge(second)
		return conflict != nil && conflict.State == "conflict"
	})
	if conflict.BlockedCode != "conflict" || conflict.Approval != nil || p3MergeGit(t, f.project, "rev-parse", "refs/heads/main") != main {
		t.Fatalf("conflict changed main or advertised an approval: %+v", conflict)
	}
	f.mergeTodo(second, "conflict")
	return second, conflict, main
}

func TestP3E2EMergeConflictKeepsMainAndOpensTodo(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
	second, conflict, main := f.makeConflict()
	candidate, err := f.Store.MergeBranchIntent(f.ctx, second, conflict.CandidateRev)
	if err != nil {
		t.Fatal(err)
	}
	f.deliveryAction(second, "requeue", conflict.CandidateRev, 409)
	f.deliveryAction(second, "discard", conflict.CandidateRev, 202)
	if merge := f.merge(second); merge == nil || merge.State != "rejected" || merge.Approval != nil {
		t.Fatalf("discard did not close the candidate: %+v", merge)
	}
	if tip := p3MergeGit(t, f.project, "rev-parse", candidate.BranchRef); tip != candidate.CandidateOID ||
		p3MergeGit(t, f.project, "rev-parse", "refs/heads/main") != main {
		t.Fatalf("discard moved the target or the retained candidate: tip=%q, candidate=%+v", tip, candidate)
	}
	var page struct{ Todos []store.BotTodo }
	f.call("GET", "/api/v1/todos?kind=blocked_change", "", 200, &page)
	if slices.ContainsFunc(page.Todos, func(todo store.BotTodo) bool { return todo.SourceID == second }) {
		t.Fatalf("discard left an open todo: %+v", page.Todos)
	}
	var detail struct{ State string }
	f.call("GET", "/api/v1/auto-tasks/"+second, "", 200, &detail)
	if detail.State != autowork.StateDiscarded {
		t.Fatalf("discarded task detail state=%q", detail.State)
	}
	f.deliveryAction(second, "discard", conflict.CandidateRev, 409)
}

func TestP3E2EMergeConflictFollowup(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
	old, conflict, latest := f.makeConflict()
	oldAgent, err := f.Store.AgentForTask(f.ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	request, _ := json.Marshal(map[string]any{"action": "resolve_conflict", "candidate_rev": conflict.CandidateRev})
	type accepted struct {
		Seq    int64  `json:"seq"`
		TaskID string `json:"task_id"`
	}
	var first, replay accepted
	path := "/api/v1/auto-tasks/" + old + "/delivery-action"
	f.call("POST", path, string(request), 202, &first)
	f.call("POST", path, string(request), 202, &replay)
	if first != replay || first.Seq <= 0 || first.TaskID == "" || first.TaskID == old {
		t.Fatalf("bad durable follow-up: %+v %+v", first, replay)
	}
	fresh := f.approval(first.TaskID)
	var detail struct{ Follows string }
	f.call("GET", "/api/v1/auto-tasks/"+first.TaskID, "", 200, &detail)
	current := f.merge(old)
	if detail.Follows != old || current.State != "conflict" || current.ContinuationTaskID != first.TaskID || current.BranchRef == "" || fresh.TargetOID != latest {
		t.Fatalf("wrong relationship or target before review: %+v / %+v / %+v", detail, current, fresh)
	}
	var team struct{ Items []httpapi.AgentTeamItem }
	f.call("GET", "/api/v1/bots/"+f.lead.BotID+"/team?include_finished=1", "", 200, &team)
	if !slices.ContainsFunc(team.Items, func(item httpapi.AgentTeamItem) bool { return item.TaskID == first.TaskID && item.Follows == old }) {
		t.Fatalf("team missing follow-up: %+v", team.Items)
	}
	newAgent, err := f.Store.AgentForTask(f.ctx, first.TaskID)
	if err != nil || newAgent.CopyID == oldAgent.CopyID {
		t.Fatalf("follow-up did not use a fresh copy: %+v (%v)", newAgent, err)
	}
	seed, err := os.ReadFile(filepath.Join(f.Cfg.DataDir, "repair-input"))
	if err != nil || !strings.Contains(p3MergeGit(t, f.project, "show", strings.TrimSpace(string(seed))+":README.md"), "<<<<<<<") {
		t.Fatalf("follow-up was not seeded with the conflicted content: %s (%v)", seed, err)
	}
	branchTip := p3MergeGit(t, f.project, "rev-parse", current.BranchRef)
	f.approve(first.TaskID, fresh)
	f.merged(first.TaskID, fresh.CandidateTreeOID)
	preserved, err := f.Store.AgentForTask(f.ctx, old)
	if err != nil || preserved != oldAgent || deepTaskState(t, f.botE2EHub, old) != autowork.StateDone {
		t.Fatalf("original task was resurrected: %+v (%v)", preserved, err)
	}
	if done := f.merge(old); done.State != "superseded" || done.ContinuationTaskID != first.TaskID ||
		p3MergeGit(t, f.project, "rev-parse", done.BranchRef) != branchTip || p3MergeGit(t, f.project, "show", "HEAD:README.md") != "z" {
		t.Fatalf("repair did not merge or preserve original candidate: %+v", done)
	}
}

func TestP3E2EMergeConflictFollowupRejectsOneSidedRepair(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{verify: "test -s README.md"})
	old, conflict, target := f.makeConflict()
	deepFile(t, filepath.Join(f.Cfg.DataDir, "one-sided-repair"), "")
	var follow struct {
		TaskID string `json:"task_id"`
	}
	f.call("POST", "/api/v1/auto-tasks/"+old+"/delivery-action",
		fmt.Sprintf(`{"action":"resolve_conflict","candidate_rev":%d}`, conflict.CandidateRev), 202, &follow)
	var blocked *httpapi.TaskMergeView
	f.wait("one-sided repair blocked by review", func() bool {
		var code string
		err := f.Store.DB().QueryRowContext(f.ctx, `SELECT json_extract(record,'$.BlockedCode') FROM bot_merge_entries
		 WHERE task_id=? AND state='blocked' ORDER BY candidate_rev DESC LIMIT 1`, follow.TaskID).Scan(&code)
		if err != nil || code != "review_failed" {
			return false
		}
		blocked = f.merge(follow.TaskID)
		return blocked != nil && blocked.State == "blocked"
	})
	var hard, verified, independent, required bool
	var reason string
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT json_extract(payload,'$.hard_gate_ok'),json_extract(payload,'$.verified'),
	 json_extract(payload,'$.independent_ok'),json_extract(payload,'$.require_independent'),json_extract(payload,'$.reason')
	 FROM events WHERE type=? AND task_id=? ORDER BY seq DESC LIMIT 1`, event.TaskReviewed, follow.TaskID).
		Scan(&hard, &verified, &independent, &required, &reason); err != nil {
		t.Fatal(err)
	}
	if !hard || !verified || independent || !required || !strings.Contains(reason, "candidate dropped target-side intent") {
		t.Fatalf("review did not reject the one-sided result: hard=%v verified=%v independent=%v required=%v, reason=%q", hard, verified, independent, required, reason)
	}
	if blocked.Approval != nil || f.merge(old).State != "conflict" || p3MergeGit(t, f.project, "rev-parse", "refs/heads/main") != target {
		t.Fatalf("failed review exposed an approval or changed target: %+v", blocked)
	}
}

func TestP3E2EMergeRetryReviewPinsFailureAcrossRestart(t *testing.T) {
	t.Setenv("SOUS_BOT_AGENTS", "1")
	t.Setenv("SOUS_BOT_CHAT", "1")
	home, project := t.TempDir(), botAgentGitFixture(t)
	t.Setenv("SOUS_HOME", home)
	script := &p3MergeScript{verify: "test -s README.md"}
	catalog := hub.LocalAgents{Default: leadagent.Name, BotChat: true, BotAgents: true, AutoWork: p3MergeRunner(t, home, project),
		AgentProbeTimeout: 30 * time.Second,
		AutoModel: func(identity string) (autowork.Model, bool) {
			return autowork.Model{ID: "scripted-helper", Identity: identity, Provider: script}, identity != ""
		},
		Choices: map[string]hub.AgentFactory{leadagent.Name: func(d hub.AgentDeps) (hub.AgentModule, error) {
			return desktopLead(d, leadagent.Options{Model: leadagent.Model{ID: "scripted", Identity: "scripted-v1", Provider: script}})
		}}}
	deepProfiles(&catalog, script)
	initial, stop := deepRestartHub(t, home, catalog, func(ctx context.Context, h *hub.Hub) error {
		if _, err := h.Log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "project-one", Name: "project-one"})); err != nil {
			return err
		}
		return h.AutoWork.Bind(ctx, "project-one", project)
	})
	deepWait(t, "P3 activation", initial.Store.BotAgentsEnabled)
	f := &p3MergeE2E{botE2EHub: initial, t: t, project: project}
	original, conflict, target := f.makeConflict()
	deepFile(t, filepath.Join(home, "one-sided-repair"), "")
	var follow struct {
		TaskID string `json:"task_id"`
	}
	f.call("POST", "/api/v1/auto-tasks/"+original+"/delivery-action",
		fmt.Sprintf(`{"action":"resolve_conflict","candidate_rev":%d}`, conflict.CandidateRev), 202, &follow)
	task := follow.TaskID
	type failurePin struct {
		Reason     string                  `json:"reason"`
		OID        string                  `json:"candidate_oid"`
		Revision   int64                   `json:"candidate_rev"`
		Generation int64                   `json:"failure_generation"`
		Approval   *httpapi.MergeSelection `json:"approval_pin"`
	}
	failure := func(previous int64) (pin failurePin) {
		t.Helper()
		f.wait("actionable failed review", func() bool {
			var page struct {
				Todos []struct {
					SourceID  string     `json:"source_id"`
					MergeTodo failurePin `json:"merge_todo"`
				}
			}
			f.call("GET", "/api/v1/todos?kind=blocked_change", "", 200, &page)
			for _, todo := range page.Todos {
				if todo.SourceID == task && todo.MergeTodo.Reason == "review_failed" && todo.MergeTodo.Generation > previous {
					pin = todo.MergeTodo
					return true
				}
			}
			return false
		})
		if m := f.merge(task); m == nil || m.State != "blocked" || m.Approval != nil || pin.Approval != nil ||
			pin.OID == "" || pin.Revision != m.CandidateRev || p3MergeGit(t, project, "rev-parse", "refs/heads/main") != target {
			t.Fatalf("failed review exposed approval or changed target: merge=%+v pin=%+v", m, pin)
		}
		return pin
	}
	retry := func(id string, pin failurePin, status int) int64 {
		t.Helper()
		body := fmt.Sprintf(`{"action":"retry_review","candidate_rev":%d,"candidate_oid":%q,"failure_generation":%d}`, pin.Revision, pin.OID, pin.Generation)
		var out struct {
			Seq   int64
			Error struct{ Code string }
		}
		f.call("POST", "/api/v1/auto-tasks/"+id+"/delivery-action", body, status, &out)
		if status == 409 && out.Error.Code != "stale_version" || status == 202 && out.Seq <= pin.Generation {
			t.Fatalf("unexpected retry response: %+v", out)
		}
		return out.Seq
	}
	first := failure(0)
	invalid := first
	invalid.OID = strings.Repeat("0", len(first.OID))
	retry(task, invalid, 409)
	invalid = first
	invalid.Revision++
	retry(task, invalid, 409)
	invalid = first
	invalid.Generation--
	retry(task, invalid, 409)
	conflictPin := failurePin{Revision: conflict.CandidateRev}
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT json_extract(record,'$.CandidateOID'),json_extract(record,'$.Version')
 FROM bot_merge_entries WHERE task_id=? AND candidate_rev=?`, original, conflictPin.Revision).Scan(&conflictPin.OID, &conflictPin.Generation); err != nil {
		t.Fatal(err)
	}
	retry(original, conflictPin, 409)
	before, err := f.Store.AgentForTask(f.ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	firstRetry := retry(task, first, 202)
	retry(task, first, 409)
	second := failure(first.Generation)
	if second.Revision != first.Revision || second.OID != first.OID {
		t.Fatalf("retry changed the candidate: %+v -> %+v", first, second)
	}
	stop()
	resumed, _ := deepRestartHub(t, home, catalog, nil)
	deepWait(t, "P3 reactivation", resumed.Store.BotAgentsEnabled)
	f.botE2EHub = resumed
	if got := failure(first.Generation); got != second {
		t.Fatalf("restart changed failure pin: %+v -> %+v", second, got)
	}
	retry(task, first, 409)
	script.acceptSameRepair.Store(true)
	secondRetry := retry(task, second, 202)
	retry(task, second, 409)
	fresh := f.approval(task)
	if fresh.CandidateRev != first.Revision || fresh.CandidateOID != first.OID || fresh.TargetOID != target ||
		p3MergeGit(t, project, "rev-parse", "refs/heads/main") != target {
		t.Fatalf("retry did not wait with the same candidate and target: %+v", fresh)
	}
	if after, err := f.Store.AgentForTask(f.ctx, task); err != nil || after != before {
		t.Fatalf("review retry relaunched or changed the development session: before=%+v after=%+v err=%v", before, after, err)
	}
	for _, window := range [][2]int64{{firstRetry, secondRetry}, {secondRetry, 1 << 62}} {
		var checks int
		if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM events s JOIN events r
	 ON r.task_id=s.task_id AND json_extract(r.payload,'$.start_seq')=s.seq AND r.type=?
	 WHERE s.task_id=? AND s.type=? AND json_extract(s.payload,'$.Version')>? AND s.seq<?`, event.BotAgentVerificationFinished,
			task, event.BotAgentVerificationStarted, window[0], window[1]).Scan(&checks); err != nil || checks != 1 {
			t.Fatalf("retry %d did not run exactly one fresh acceptance verification: count=%d err=%v", window[0], checks, err)
		}
	}
	var accepted, removals, approvals, applyIntents int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT
	 (SELECT count(*) FROM events WHERE task_id=? AND type=? AND json_extract(payload,'$.action')='retry_review'),
	 (SELECT count(*) FROM events WHERE type=? AND json_extract(payload,'$.source_id')=? AND json_extract(payload,'$.action')='remove'),
	 (SELECT count(*) FROM bot_merge_approvals WHERE task_id=?),
	 (SELECT count(*) FROM events WHERE task_id=? AND json_extract(payload,'$.value.State')='apply_intended')`,
		task, event.BotAgentDeliveryAction, event.BotTodoChanged, task, task, task).Scan(&accepted, &removals, &approvals, &applyIntents); err != nil ||
		accepted != 2 || removals != 2 || approvals != 0 || applyIntents != 0 {
		t.Fatalf("unexpected retry journal: retries=%d removals=%d approvals=%d apply_intents=%d err=%v", accepted, removals, approvals, applyIntents, err)
	}
	f.approve(task, fresh)
	f.merged(task, fresh.CandidateTreeOID)
}

func TestP3E2EMergeConflictFollowupResumesAfterRestart(t *testing.T) {
	t.Setenv("SOUS_BOT_AGENTS", "1")
	t.Setenv("SOUS_BOT_CHAT", "1")
	home, project := t.TempDir(), botAgentGitFixture(t)
	t.Setenv("SOUS_HOME", home)
	deepFile(t, filepath.Join(home, "hold-repair"), "")
	script := &p3MergeScript{}
	catalog := hub.LocalAgents{Default: leadagent.Name, BotChat: true, BotAgents: true, AutoWork: p3MergeRunner(t, home, project),
		AgentProbeTimeout: 30 * time.Second,
		AutoModel: func(identity string) (autowork.Model, bool) {
			return autowork.Model{ID: "scripted-helper", Identity: identity, Provider: script}, identity != ""
		},
		Choices: map[string]hub.AgentFactory{leadagent.Name: func(d hub.AgentDeps) (hub.AgentModule, error) {
			return desktopLead(d, leadagent.Options{Model: leadagent.Model{ID: "scripted", Identity: "scripted-v1", Provider: script}})
		}}}
	deepProfiles(&catalog, script)
	initial, stop := deepRestartHub(t, home, catalog, func(ctx context.Context, h *hub.Hub) error {
		if _, err := h.Log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "project-one", Name: "project-one"})); err != nil {
			return err
		}
		return h.AutoWork.Bind(ctx, "project-one", project)
	})
	// Hub startup can precede protocol attestation; don't enqueue a P2 task.
	deepWait(t, "P3 activation before first dispatch", initial.Store.BotAgentsEnabled)
	f := &p3MergeE2E{botE2EHub: initial, t: t, project: project}
	old, conflict, tip := f.makeConflict()
	var result struct {
		TaskID string `json:"task_id"`
	}
	f.call("POST", "/api/v1/auto-tasks/"+old+"/delivery-action", fmt.Sprintf(`{"action":"resolve_conflict","candidate_rev":%d}`, conflict.CandidateRev), 202, &result)
	deepWait(t, "first repair prompt", func() bool { _, err := os.Stat(filepath.Join(home, "first-repair-prompt")); return err == nil })
	before, err := f.Store.AgentForTask(f.ctx, result.TaskID)
	if err != nil || before.SessionIncarnation != 1 {
		t.Fatalf("initial repair owner: %+v (%v)", before, err)
	}
	stop()
	restarted, _ := deepRestartHub(t, home, catalog, nil)
	deepWait(t, "P3 activation after restart", restarted.Store.BotAgentsEnabled)
	f.botE2EHub = restarted
	fresh := f.approval(result.TaskID)
	after, err := f.Store.AgentForTask(f.ctx, result.TaskID)
	if err != nil || after.ID != before.ID || after.CopyID != before.CopyID || after.RuntimeEpoch <= before.RuntimeEpoch || after.SessionIncarnation != 2 || fresh.TargetOID != tip {
		t.Fatalf("repair did not safely resume on the seeded copy: %+v -> %+v, %+v (%v)", before, after, fresh, err)
	}
	if original := f.merge(old); original.State != "conflict" || original.ContinuationTaskID != result.TaskID {
		t.Fatalf("original delivery did not survive restart: %+v", original)
	}
	f.approve(result.TaskID, fresh)
	f.merged(result.TaskID, fresh.CandidateTreeOID)
	if original := f.merge(old); original.State != "superseded" {
		t.Fatalf("original not superseded after recovered merge: %+v", original)
	}
}

func (f *p3MergeE2E) mergeTodo(task, reason string) {
	f.t.Helper()
	var page struct{ Todos []store.BotTodo }
	f.call("GET", "/api/v1/todos?kind=blocked_change", "", 200, &page)
	i := slices.IndexFunc(page.Todos, func(todo store.BotTodo) bool {
		return todo.SourceID == task && todo.Kind == "blocked_change" && todo.MessageID != ""
	})
	if i < 0 {
		f.t.Fatalf("task %s lacks an anchored merge todo: %+v", task, page.Todos)
	}
	todo := page.Todos[i]
	if todo.MergeTodo == nil || todo.MergeTodo.TaskID != task || todo.MergeTodo.Reason != reason || todo.MergeTodo.Approval != (reason == "needs_review") {
		f.t.Fatalf("todo did not expose the trusted candidate for %s: %+v", reason, todo.MergeTodo)
	}
	if reason == "conflict" && (todo.MergeTodo.PathCount != 1 || !slices.Equal(todo.MergeTodo.Paths, []string{"README.md"})) {
		f.t.Fatalf("todo did not expose the conflict paths: %+v", todo.MergeTodo)
	}
	stored, err := f.Store.BotTodos(f.ctx, todo.Kind, todo.BotID, 10)
	if err != nil || !slices.ContainsFunc(stored, func(entry store.BotTodo) bool {
		return entry.ID == todo.ID && entry.MessageID == todo.MessageID && entry.MergeTodo != nil && entry.MergeTodo.Reason == reason
	}) {
		f.t.Fatalf("anchored todo lacks persisted reason=%s: %+v, err=%v", reason, stored, err)
	}
	if f.ws == nil {
		return
	}
	f.waitFrame(event.BotTodoChanged, func(frame event.Event) bool {
		var p event.BotTodoChangedPayload
		return frame.Decode(&p) == nil && p.TodoID == todo.ID && p.SourceID == task && p.Kind == todo.Kind &&
			p.ConversationID == todo.ConversationID && p.MessageID == todo.MessageID && p.Action == "upsert"
	})
}

type p3MergePermissions struct {
	Permissions struct {
		Version   int64
		Requested struct {
			AutoMerge bool `json:"auto_merge"`
		}
		Effective struct {
			AutoMerge bool `json:"auto_merge"`
		}
	}
}

func TestP3E2EMergeRejectsOldPolicyPreview(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
	task := f.launch("x")
	approval := f.approval(task)
	head := p3MergeGit(t, f.project, "rev-parse", "refs/heads/main")
	path := "/api/v1/bots/" + f.lead.BotID + "/permissions"
	var initial, updated p3MergePermissions
	f.call("GET", path, "", 200, &initial)
	// Explicitly save the default (off) so the policy revision changes without
	// granting an automatic writer that could race the stale owner decision.
	f.call("PATCH", path, fmt.Sprintf(`{"version":%d,"changes":{"auto_merge":false}}`, initial.Permissions.Version), 200, &updated)
	if updated.Permissions.Version <= initial.Permissions.Version || updated.Permissions.Effective.AutoMerge {
		t.Fatalf("test did not advance the live policy with auto-merge off: %+v -> %+v", initial, updated)
	}
	if m := f.merge(task); m == nil || m.Approval != nil {
		t.Fatalf("task still advertises the approval from the old policy: %+v", m)
	}
	body, _ := json.Marshal(approval)
	var denied struct{ Error struct{ Code string } }
	f.call("POST", "/api/v1/auto-tasks/"+task+"/merge", string(body), 409, &denied)
	var approvals int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_merge_approvals WHERE task_id=?`, task).Scan(&approvals); err != nil || approvals != 0 || denied.Error.Code != "stale_version" || p3MergeGit(t, f.project, "rev-parse", "refs/heads/main") != head {
		t.Fatalf("old policy was not fenced: error=%q approvals=%d db_error=%v", denied.Error.Code, approvals, err)
	}
}

func TestP3E2EPlainPolicyReviewRefresh(t *testing.T) {
	for _, command := range []string{"", "test -s README.md"} {
		name := "manual_after_refresh"
		if command != "" {
			name = "blocked_with_command"
		}
		t.Run(name, func(t *testing.T) {
			project := botAgentProjectDir(t)
			path := filepath.Join(project, "README.md")
			if err := os.WriteFile(path, []byte("original\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			f := newP3MergeProjectE2E(t, &p3MergeScript{verify: command}, project)
			task := f.launch("x")
			old := f.approval(task)
			candidate := func() store.MergeCandidate {
				entries, err := f.Store.MergeCandidates(f.ctx, "project-one", 10)
				if err != nil || len(entries) != 1 || entries[0].TaskID != task {
					t.Fatalf("candidate: %+v (%v)", entries, err)
				}
				return entries[0]
			}
			initial := candidate()
			permissions := "/api/v1/bots/" + f.lead.BotID + "/permissions"
			var before, after p3MergePermissions
			f.call("GET", permissions, "", 200, &before)
			f.call("PATCH", permissions, fmt.Sprintf(`{"version":%d,"changes":{"auto_merge":false}}`, before.Permissions.Version), 200, &after)
			if after.Permissions.Version <= before.Permissions.Version || after.Permissions.Effective.AutoMerge {
				t.Fatal("policy did not advance with auto merge off")
			}
			unchanged := func() {
				t.Helper()
				data, err := os.ReadFile(path)
				var approvals int
				if err != nil || string(data) != "original\n" {
					t.Fatalf("unexpected writeback: %q (%v)", data, err)
				}
				if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_merge_approvals WHERE task_id=?`, task).Scan(&approvals); err != nil || approvals != 0 {
					t.Fatalf("approval count=%d (%v)", approvals, err)
				}
			}
			mergePath := "/api/v1/auto-tasks/" + task + "/merge"
			var denied struct{ Error struct{ Code string } }
			body, _ := json.Marshal(old)
			f.call("POST", mergePath, string(body), 409, &denied)
			if denied.Error.Code != "stale_version" {
				t.Fatalf("old approval: %+v", denied)
			}
			m := f.merge(task)
			if m == nil || m.Approval != nil {
				t.Fatalf("old approval remains visible: %+v", m)
			}
			action := "/api/v1/auto-tasks/" + task + "/delivery-action"
			pin := m.ReviewRefresh
			if command != "" {
				if pin != nil || m.BlockedCode != "verify_unproven" {
					t.Fatalf("command should require fresh evidence: %+v", m)
				}
				pin = store.PlainReviewRefreshPin(initial, after.Permissions.Version)
			}
			if pin == nil || pin.Revision != old.CandidateRev || pin.ManifestDigest != old.ManifestDigest {
				t.Fatalf("wrong refresh pin: %+v", pin)
			}
			body, _ = json.Marshal(struct {
				Action string `json:"action"`
				*store.PlainReviewRefresh
			}{"refresh_review", pin})
			if command != "" {
				f.call("POST", action, string(body), 409, &denied)
				if denied.Error.Code != "verify_unproven" || candidate().ManualReviewAfter != 0 {
					t.Fatalf("command recovery was not refused: %+v", denied)
				}
				unchanged()
				return
			}
			var accepted struct{ Seq int64 }
			f.call("POST", action, string(body), 202, &accepted)
			if accepted.Seq <= initial.ReviewSeq {
				t.Fatalf("bad durable refresh sequence: %+v", accepted)
			}
			unchanged()
			f.call("POST", action, string(body), 409, &denied)
			fresh := f.approval(task)
			now := candidate()
			var independent bool
			if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT json_extract(payload,'$.independent_ok') FROM events WHERE seq=? AND type=? AND task_id=?`, now.ReviewSeq, event.TaskReviewed, task).Scan(&independent); err != nil || !independent {
				t.Fatalf("no new independent review: %v", err)
			}
			if now.ReviewSeq <= accepted.Seq || now.ManualReviewAfter != accepted.Seq || now.PolicyVersion != after.Permissions.Version || fresh.CandidateRev != old.CandidateRev || fresh.ManifestDigest != old.ManifestDigest || fresh.ApprovalVersion == old.ApprovalVersion {
				t.Fatalf("refresh changed candidate or reused old review: %+v %+v", now, fresh)
			}
			body, _ = json.Marshal(old)
			f.call("POST", mergePath, string(body), 409, &denied)
			if denied.Error.Code != "stale_version" {
				t.Fatalf("old approval rebound after refresh: %+v", denied)
			}
			unchanged()
			id := f.approve(task, fresh)
			f.wait("ordinary-folder refreshed approval writes once", func() bool { m := f.merge(task); return m != nil && m.State == "merged" })
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "x\n" {
				t.Fatalf("fresh approval did not write: %q (%v)", data, err)
			}
			var approvals, uses int
			if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT (SELECT count(*) FROM bot_merge_approvals WHERE task_id=?), (SELECT count(*) FROM events WHERE type=? AND json_extract(payload,'$.ID')=?)`, task, event.BotAgentMergeApprovalUsed, id).Scan(&approvals, &uses); err != nil || approvals != 1 || uses != 1 {
				t.Fatalf("approvals=%d uses=%d (%v)", approvals, uses, err)
			}
		})
	}
}

func TestP3E2EMergeAutomaticWritebackWithOwnerOptIn(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
	path := "/api/v1/bots/" + f.lead.BotID + "/permissions"
	var initial, enabled p3MergePermissions
	f.call("GET", path, "", 200, &initial)
	if initial.Permissions.Requested.AutoMerge || initial.Permissions.Effective.AutoMerge {
		t.Fatal("auto-merge must be off by default")
	}
	f.call("PATCH", path, fmt.Sprintf(`{"version":%d,"changes":{"auto_merge":true}}`, initial.Permissions.Version), 200, &enabled)
	if !enabled.Permissions.Requested.AutoMerge || !enabled.Permissions.Effective.AutoMerge || enabled.Permissions.Version != initial.Permissions.Version+1 {
		t.Fatalf("owner opt-in was not applied: %+v", enabled)
	}
	f.waitFrame(event.BotChanged, func(frame event.Event) bool {
		var p event.BotChangedPayload
		return frame.Decode(&p) == nil && p.BotID == f.lead.BotID && p.Reason == "permissions" && p.PermVersion == enabled.Permissions.Version
	})
	main := p3MergeGit(t, f.project, "rev-parse", "refs/heads/main")
	task := f.launch("x")
	f.wait("automatic merge with owner opt-in", func() bool {
		m := f.merge(task)
		return m != nil && m.State == "merged"
	})
	candidates, err := f.Store.MergeCandidates(f.ctx, "project-one", 10)
	if err != nil || len(candidates) != 1 || candidates[0].TaskID != task || candidates[0].SourceBaseOID != main || candidates[0].CandidateTreeOID == "" {
		t.Fatalf("automatic merge lacks a pinned result: %+v, err=%v", candidates, err)
	}
	f.merged(task, candidates[0].CandidateTreeOID)
	if got := p3MergeGit(t, f.project, "show", "refs/heads/main:README.md"); got != "x" {
		t.Fatalf("automatic writeback did not edit main: %q", got)
	}
	var manual int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_merge_approvals WHERE task_id=?`, task).Scan(&manual); err != nil || manual != 0 {
		t.Fatalf("automatic merge recorded a manual approval: %d, err=%v", manual, err)
	}
}

func TestP3E2EMergeDefaultOffRequiresManualApproval(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
	main := p3MergeGit(t, f.project, "rev-parse", "refs/heads/main")
	task := f.launch("x")
	approval := f.approval(task)
	var reviewed bool
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND type=?
	 AND json_extract(payload,'$.hard_gate_ok')=1 AND json_extract(payload,'$.verified')=1 AND json_extract(payload,'$.independent_ok')=1)`,
		task, event.TaskReviewed).Scan(&reviewed); err != nil || !reviewed {
		t.Fatalf("default-off candidate did not pass independent review: reviewed=%t, err=%v", reviewed, err)
	}
	m := f.merge(task)
	if m.State != "blocked" || m.BlockedCode != "needs_review" || approval.TargetOID != main ||
		p3MergeGit(t, f.project, "rev-parse", "refs/heads/main") != main {
		t.Fatalf("review without auto-merge opt-in did not wait for owner approval: %+v", m)
	}
	f.mergeTodo(task, "needs_review")
}

func TestP3E2ENegativeReviewDeniesMergeWithoutWrites(t *testing.T) {
	for _, plain := range []bool{false, true} {
		name := "git"
		if plain {
			name = "plain"
		}
		t.Run(name, func(t *testing.T) {
			var project string
			if plain {
				project = botAgentProjectDir(t)
				if err := os.WriteFile(filepath.Join(project, "README.md"), []byte("original\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				project = botAgentGitFixture(t)
			}
			beforeFile, err := os.ReadFile(filepath.Join(project, "README.md"))
			if err != nil {
				t.Fatal(err)
			}
			f := newP3MergeProjectE2E(t, &p3MergeScript{rejectReview: true}, project)
			task := f.launch("x")
			f.wait("failed review", func() bool {
				m := f.merge(task)
				return m != nil && m.BlockedCode == "review_failed"
			})
			m := f.merge(task)
			if m.Approval != nil || m.ReviewRefresh != nil || !strings.Contains(m.ReviewReason, "scripted review") {
				t.Fatalf("negative verdict: %+v", m)
			}
			f.mergeTodo(task, "review_failed")
			entries, err := f.Store.MergeCandidates(f.ctx, "project-one", 10)
			if err != nil || len(entries) != 1 {
				t.Fatalf("candidates: %+v %v", entries, err)
			}
			c := entries[0]
			// Simulate an old client submitting an otherwise well-formed request.
			var pin httpapi.MergeSelection
			pin.CandidateRev, pin.ApprovalVersion = c.Revision, httpapi.MergeApprovalVersion(c, c.PolicyVersion)
			if plain {
				pin.ManifestDigest = c.ManifestDigest
			} else {
				pin.CandidateOID = c.CandidateOID
				pin.CandidateTreeOID, pin.TargetOID = c.SourceTreeOID, c.SourceBaseOID
			}
			body, err := json.Marshal(pin)
			if err != nil {
				t.Fatal(err)
			}
			before, err := f.Store.LastSeq(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			var denied struct{ Error struct{ Code string } }
			f.call("POST", "/api/v1/auto-tasks/"+task+"/merge", string(body), 409, &denied)
			var writes int
			if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM events WHERE seq>? AND task_id=?`, before, task).Scan(&writes); err != nil || writes != 0 || denied.Error.Code != "stale_version" {
				t.Fatalf("denial wrote %d task events: %+v %v", writes, denied, err)
			}
			afterFile, err := os.ReadFile(filepath.Join(project, "README.md"))
			if err != nil || string(afterFile) != string(beforeFile) {
				t.Fatalf("denied request changed target: %v", err)
			}
		})
	}
}

func TestP3E2ELatestNegativeReviewRevokesOpenedPreview(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
	task := f.launch("x")
	opened := f.approval(task)
	entries, err := f.Store.MergeCandidates(f.ctx, "project-one", 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("candidates: %+v %v", entries, err)
	}
	c := entries[0]
	review := event.New(event.TaskReviewed, event.ActorSupervisor, "", map[string]any{
		"candidate": botchat.MergeCandidatePin{TaskID: task, ProjectID: c.ProjectID, Revision: c.Revision, ManifestDigest: c.ManifestDigest,
			TargetRef: c.TargetRef, TargetOID: opened.TargetOID, CandidateOID: opened.CandidateOID, CandidateTreeOID: opened.CandidateTreeOID},
		"policy_version": c.PolicyVersion, "hard_gate_ok": true, "verified": true, "pass": false, "independent_ok": false, "reason": "later rejection",
	})
	review.TaskID = task
	if _, err := f.Log.Append(f.ctx, review); err != nil {
		t.Fatal(err)
	}
	if latest := f.merge(task); latest.Approval != nil || latest.BlockedCode != "review_failed" || latest.ReviewReason != "later rejection" {
		t.Fatalf("old approval survives latest rejection: %+v", latest)
	}
	var page struct {
		Todos []struct {
			SourceID  string `json:"source_id"`
			Title     string `json:"title"`
			MergeTodo struct {
				store.MergeTodo
				ApprovalPin *httpapi.MergeSelection `json:"approval_pin"`
			} `json:"merge_todo"`
		}
	}
	f.call("GET", "/api/v1/todos?kind=blocked_change", "", 200, &page)
	if len(page.Todos) != 1 || page.Todos[0].SourceID != task || page.Todos[0].Title != "审查未通过" || page.Todos[0].MergeTodo.Approval || page.Todos[0].MergeTodo.ApprovalPin != nil {
		t.Fatalf("old todo survives latest rejection: %+v", page)
	}
	body, err := json.Marshal(opened)
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.Store.LastSeq(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.call("POST", "/api/v1/auto-tasks/"+task+"/merge", string(body), 409, nil)
	var writes int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM events WHERE seq>? AND task_id=?`, before, task).Scan(&writes); err != nil || writes != 0 {
		t.Fatalf("rejected opened preview wrote %d task events (%v)", writes, err)
	}
}

func TestP3E2EMergeDeclaredOverlapFromLiveAgents(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
	var pools struct{ Pools []httpapi.QuotaPoolView }
	f.call("GET", "/api/v1/quota-pools", "", 200, &pools)
	if len(pools.Pools) != 1 {
		t.Fatalf("missing fixture quota pool: %+v", pools.Pools)
	}
	p := pools.Pools[0]
	f.call("PATCH", "/api/v1/quota-pools/"+p.ID, fmt.Sprintf(`{"config_version":%d,"configured_limit":2}`, p.ConfigVersion), 200, nil)
	marker := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(f.Cfg.DataDir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	marker("hold-first")
	defer func() {
		// Unblock both fixture processes even if an assertion fails.
		for _, name := range []string{"release-first", "release-second"} {
			if err := os.WriteFile(filepath.Join(f.Cfg.DataDir, name), nil, 0o600); err != nil {
				t.Error(err)
			}
		}
	}()
	first, second := f.launch("x"), f.launch("y")
	f.wait("both agents holding live copies", func() bool {
		_, a := os.Stat(filepath.Join(f.Cfg.DataDir, "first-copy-ready"))
		_, b := os.Stat(filepath.Join(f.Cfg.DataDir, "second-copy-ready"))
		return a == nil && b == nil
	})
	path := "/api/v1/bots/" + f.lead.BotID + "/work-warnings"
	var page struct{ Warnings []httpapi.WorkWarningView }
	f.wait("Hub creates the overlap warning", func() bool {
		f.call("GET", path+"?active=1", "", 200, &page)
		return len(page.Warnings) != 0
	})
	if len(page.Warnings) != 1 {
		t.Fatalf("expected one scope overlap: %+v", page.Warnings)
	}
	w := page.Warnings[0]
	if w.Kind != "declared_overlap" || w.State != "active" || w.PathCount != 1 || !slices.Equal(w.Paths, []string{"README.md"}) || len(w.Tasks) != 2 {
		t.Fatalf("wrong scope overlap: %+v", w)
	}
	for _, id := range []string{first, second} {
		if !slices.ContainsFunc(w.Tasks, func(task httpapi.WorkWarningTask) bool {
			return task.TaskID == id && task.AgentID != "" && task.ConversationID != ""
		}) {
			t.Fatalf("scope overlap lacks visible task %s: %+v", id, w.Tasks)
		}
	}
	frame := f.waitFrame(event.BotWorkWarningChanged, func(frame event.Event) bool {
		var p event.BotWorkWarningChangedPayload
		return frame.Decode(&p) == nil && p.BotID == f.lead.BotID && p.ProjectID == "project-one" &&
			p.WarningID == w.ID && p.Revision == w.Revision && p.Action == "upsert"
	})
	if frame.Seq < w.Revision {
		t.Fatalf("warning frame %d predates persisted revision %d", frame.Seq, w.Revision)
	}
	marker("release-first")
	f.wait("Hub resolves the warning after the first agent ends", func() bool {
		f.call("GET", path, "", 200, &page)
		return len(page.Warnings) == 1 && page.Warnings[0].ID == w.ID && page.Warnings[0].State == "resolved"
	})
	resolved := page.Warnings[0]
	if resolved.Revision <= w.Revision {
		t.Fatalf("warning resolution did not advance the revision: %+v", resolved)
	}
	f.waitFrame(event.BotWorkWarningChanged, func(frame event.Event) bool {
		var p event.BotWorkWarningChangedPayload
		return frame.Decode(&p) == nil && p.WarningID == w.ID && p.Revision == resolved.Revision && p.Action == "resolve"
	})
}
