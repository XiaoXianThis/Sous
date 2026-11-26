//go:build darwin && arm64 && cgo

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

const p3MergeRequest = "Edit README for fixture "

type p3MergeScript struct {
	independent bool
	verify      string
	seen        sync.Map
}

func (*p3MergeScript) Name() string { return "p3-merge-script" }
func (s *p3MergeScript) Stream(_ context.Context, req provider.Request, _ func(provider.Delta)) (provider.Response, error) {
	text := func(body string) (provider.Response, error) {
		return provider.Response{Message: provider.Text(provider.RoleAssistant, body)}, nil
	}
	if req.MaxTokens == 800 && len(req.Tools) == 0 {
		return text(fmt.Sprintf(`{"merge":%t,"confidence":"high","reason":"scripted review"}`, s.independent))
	}
	var input, edit string
	for _, message := range slices.Backward(req.Messages) {
		for _, part := range message.Parts {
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
	for _, edit := range []string{"x", "y"} {
		before, after := "original\n", edit+"\n"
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
	write("merge-runner", []byte(`#!/bin/sh
set -eu
command=$1
case "$command" in
identify)
  case "$2" in */.git) exec cat repository-identity ;; *) exec cat checkout-identity ;; esac ;;
agent-protocol) printf '%s\n' '{"version":1}'; exit 0 ;;
agent-fence) exit 0 ;;
agent-session) shift ;;
*) exec ./runner "$@" ;;
esac
ref= base= key= out= verify=
while [ "$#" -gt 1 ]; do
  case "$1" in
  --target-ref) ref=$2 ;;
  --base-oid) base=$2 ;;
  --physical-key) key=$2 ;;
  --output) out=$2 ;;
  --verify) verify=$2 ;;
  esac
  shift 2
done
[ -n "$key" ] || exit 6
if [ -f plain-project ]; then
  [ -z "$ref" ] && [ -z "$base" ] && [ "$verify" = 'test -s README.md' ] || exit 6
else
  [ "$ref" = refs/heads/main ] && [ -n "$base" ] || exit 6
fi
printf '{"PhysicalKey":"%s","TargetRef":"%s","BaseOID":"%s","ManifestDigest":"fixture-base"}\n' "$key" "$ref" "$base" > "$out/copy-ready.json"
read -r start
case "$start" in *'"type":"start"'*'"helper":"codex"'*) ;; *) exit 2 ;; esac
printf '%s\n' '{"version":1,"type":"ready","id":1,"payload":{"session_id":"merge-fixture"}}'
read -r prompt
case "$prompt" in
*'Edit README for fixture y'*) edit=y; name=sous-result-yyyyyyyyyyyy ;;
*'Edit README for fixture x'*) edit=x; name=sous-result-xxxxxxxxxxxx ;;
*) exit 3 ;;
esac
trace="merge-runner-$edit.trace"
printf '%s\n' prompt_received >> "$trace"
hold=
if [ "$edit" = y ]; then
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
printf '%s\n' '{"version":1,"type":"turn_end","id":2,"payload":{"outcome":"normal_end","stop_reason":"end_turn","summary":"Edited README","evidence":"acp_response"}}'
printf '%s\n' turn_end_sent >> "$trace"
read -r stop
case "$stop" in *'"type":"control"'*'"action":"stop"'*) ;; *) printf '%s\n' unexpected_control >> "$trace"; exit 4 ;; esac
printf '%s\n' stop_received >> "$trace"
mkdir -m 700 "$out/$name"
cp "manifest-$edit" "$out/$name/manifest.json"
cp original "$out/$name/change-0001-before"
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
					Model: autowork.Model{ID: "scripted-helper", Identity: identity, Provider: script}}, identity != "" && id == a.ID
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
	body, _ := json.Marshal(botchat.UserMessage{ClientMessageID: "merge-fixture-" + edit, Body: p3MergeRequest + edit})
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
		return m != nil && m.Approval != nil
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
	f.approval(task)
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
}

func TestP3E2EMergeManualWriteback(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
	task := f.launch("x")
	approval := f.approval(task)
	if actual := p3MergeGit(t, f.project, "rev-parse", "refs/heads/main"); approval.TargetOID != actual {
		t.Fatalf("HTTP approval target %q is not the live target %q", approval.TargetOID, actual)
	}
	id := f.approve(task, approval)
	f.merged(task, approval.CandidateTreeOID)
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
	if err := json.Unmarshal(raw, &result); err != nil || result.Work.State != "done" || result.Work.Summary != "Edited README" ||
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
}

func TestP3E2EMergeConflictKeepsMainAndOpensTodo(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{})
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
	// The public page exposes the todo anchor; the linked message's Store
	// projection preserves the machine-readable reason.
	stored, err := f.Store.BotTodos(f.ctx, todo.Kind, todo.BotID, 10)
	if err != nil || !slices.ContainsFunc(stored, func(entry store.BotTodo) bool {
		return entry.ID == todo.ID && entry.MessageID == todo.MessageID && entry.MergeTodo != nil && entry.MergeTodo.Reason == reason
	}) {
		f.t.Fatalf("anchored todo lacks persisted reason=%s: %+v, err=%v", reason, stored, err)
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

func TestP3E2EMergeAutomaticWritebackWithOwnerOptIn(t *testing.T) {
	f := newP3MergeE2E(t, &p3MergeScript{independent: true})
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
	f := newP3MergeE2E(t, &p3MergeScript{independent: true})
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
