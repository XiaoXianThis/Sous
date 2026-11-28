package httpapi_test

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestRunLogStaysInChildTimeline(t *testing.T) {
	f := newP3Fixture(t, filepath.Join(t.TempDir(), "hub.db"), true)
	ctx := t.Context()
	b := botchat.AgentBinding{AgentID: testAgentID, RuntimeEpoch: 1, SessionIncarnation: 1}
	p, _, err := f.router.PrepareAgentLaunchPrompt(ctx, b, "Go ahead")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.router.CallAgentMCP(ctx, b, p.Intent.TurnNo, "report", json.RawMessage(`{"request_id":"diag","summary":"Warning: fixture diagnostic\n## Changed the login page\n2026-11-26T12:34:56Z ERROR API_KEY=fixture-secret"}`))
	if err != nil {
		t.Fatal(err)
	}

	f.login(t)
	childPath := "/api/v1/conversations/" + testChildID + "/messages"
	var page struct{ Messages []map[string]any }
	if code := f.do(t, http.MethodGet, childPath, nil, &page); code != 200 {
		t.Fatalf("child messages: %d %+v", code, page)
	}
	idx := slices.IndexFunc(page.Messages, func(m map[string]any) bool { return m["presentation"] == "run_log" })
	if idx < 0 {
		t.Fatalf("missing child log: %+v", page)
	}
	row := page.Messages[idx]
	if row["run_log"] != "Warning: fixture diagnostic\n2026-11-26T12:34:56Z ERROR API_KEY=***" || row["body"] != "" || row["summary"] != nil ||
		len(row["to"].([]any)) != 0 || len(row["receipts"].([]any)) != 0 {
		t.Fatalf("unexpected child log: %+v", row)
	}
	if _, err := f.log.Store.ResolveMessage(ctx, f.main.ID, row["id"].(string)); err == nil {
		t.Fatal("parent can resolve a child-only log")
	}
	for _, path := range []string{"/api/v1/conversations", "/api/v1/conversations/" + testChildID, "/api/v1/conversations/" + f.main.ID + "/messages"} {
		var data json.RawMessage
		if code := f.do(t, http.MethodGet, path, nil, &data); code != 200 || strings.Contains(string(data), "fixture diagnostic") {
			t.Fatalf("unexpected response on %s: %d %s", path, code, data)
		}
	}
}

func TestTranscriptTailOnlyInAuthorizedP3Detail(t *testing.T) {
	f := newP3Fixture(t, filepath.Join(t.TempDir(), "hub.db"), true)
	ctx := t.Context()
	b := botchat.AgentBinding{AgentID: testAgentID, RuntimeEpoch: 1, SessionIncarnation: 1}
	p, _, err := f.router.PrepareAgentLaunchPrompt(ctx, b, "Go ahead")
	if err != nil {
		t.Fatal(err)
	}
	mcp := botwork.AgentMCP{Router: f.router, Binding: b}
	const unique = "PRIVATE-ACP-TRANSCRIPT"
	out := guestwork.TurnOutput{Outcome: guestwork.TurnNormalEnd, TranscriptTail: unique + " API_KEY=fixture-secret", StopReason: "end_turn", Evidence: "acp_response"}
	before, err := f.log.Store.LastSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tail, err := mcp.ObserveTurn(ctx, p.Intent.TurnNo, 1, out)
	if err != nil || tail != unique+" API_KEY=***" {
		t.Fatalf("turn detail: %q, %v", tail, err)
	}
	evs, err := f.log.Store.AuditEventsSince(ctx, before, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if strings.Contains(string(ev.Payload), unique) {
			t.Fatalf("transcript in raw event: %+v", ev)
		}
	}
	f.write(t, func(w *store.Writer) error {
		raw, err := json.Marshal(guestwork.Result{TranscriptTail: tail, Summary: "OLD-UNTRUSTED"})
		if err != nil {
			return err
		}
		if _, err := w.Tx().Exec(`UPDATE auto_work SET state='done',result=? WHERE id=?`, raw, testTaskID); err != nil {
			return err
		}
		return w.AppendAgentTaskReport(f.main, testTaskID, "done", "Completed work", "OLD-UNTRUSTED", "done", true, store.TaskReportResult)
	})
	f.login(t)
	for _, path := range []string{"/api/v1/conversations", "/api/v1/conversations/" + f.main.ID + "/messages", "/api/v1/conversations/" + testChildID + "/messages"} {
		var got json.RawMessage
		if status := f.do(t, http.MethodGet, path, nil, &got); status != 200 || strings.Contains(string(got), unique) || strings.Contains(string(got), "OLD-UNTRUSTED") || strings.Contains(string(got), "transcript_tail") {
			t.Fatalf("transcript exposed: %s: %d %s", path, status, got)
		}
	}
	var detail struct {
		TranscriptTail string `json:"transcript_tail"`
	}
	if status := f.do(t, http.MethodGet, "/api/v1/auto-tasks/"+testTaskID, nil, &detail); status != 200 || detail.TranscriptTail != tail {
		t.Fatalf("authorized detail %d %+v", status, detail)
	}
}

func TestBotTaskReportViewsUseProducerProvenance(t *testing.T) {
	const oldApprovalBody = "改动已通过审查，等你确认合并；候选已保留。"
	const approvalTitle = "审查已通过，等你确认合并"
	for _, tc := range []struct {
		name, body, summary, preview, wantSummary string
		kind, wantKind                            store.TaskReportKind
		p3                                        bool
	}{
		{"typed result rejects freeform summary", "已完成执行", "未经证实的结果", "", "", store.TaskReportResult, store.TaskReportResult, true},
		{"typed approval", approvalTitle, "", approvalTitle, "", store.TaskReportApproval, store.TaskReportApproval, true},
		{"old P3 response is unproven", oldApprovalBody, "我先确认现状", "", "", "", "", true},
		{"legacy result retains summary", oldApprovalBody, "已修复登录页", "已修复登录页", "已修复登录页", "", "", false},
		{"historical approval has typed evidence", approvalTitle, "", approvalTitle, "", "", store.TaskReportApproval, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newP3Fixture(t, filepath.Join(t.TempDir(), "hub.db"), true)
			f.write(t, func(w *store.Writer) error {
				if !tc.p3 {
					if _, err := w.Tx().Exec(`UPDATE auto_work SET execution_protocol='' WHERE id=?`, testTaskID); err != nil {
						return err
					}
				}
				if tc.kind == store.TaskReportApproval {
					return publishApprovalReport(w)
				}
				if tc.kind != "" {
					return w.AppendAgentTaskReport(f.main, testTaskID, store.TaskReportReviewRequired, tc.body, tc.summary, store.TaskReportReviewNotice, false, tc.kind)
				}
				if tc.wantKind == store.TaskReportApproval {
					// Recreate an approval produced by the old writer without
					// changing the actual order or metadata of the todo events.
					if err := publishApprovalReport(w); err != nil {
						return err
					}
					if _, err := w.Tx().Exec(`UPDATE messages SET content=? WHERE id IN (SELECT id FROM bot_messages WHERE kind='report' AND conversation_id=?)`, oldApprovalBody, f.main.ID); err != nil {
						return err
					}
					_, err := w.Tx().Exec(`UPDATE bot_messages SET flags=json_set(json_remove(flags,'$.report_kind','$.report_state','$.report_version'),'$.summary','等待改动审查')
					 WHERE kind='report' AND conversation_id=?`, f.main.ID)
					return err
				}
				return w.AppendTaskReport(f.main, testTaskID, store.TaskReportReviewRequired, tc.body, tc.summary, store.TaskReportReviewNotice, false)
			})
			f.login(t)
			path := "/api/v1/conversations/" + f.main.ID
			var page struct{ Messages []map[string]any }
			if code := f.do(t, http.MethodGet, path+"/messages", nil, &page); code != 200 {
				t.Fatalf("messages: %d %+v", code, page)
			}
			i := slices.IndexFunc(page.Messages, func(m map[string]any) bool { return m["kind"] == "report" })
			if i < 0 {
				t.Fatalf("report not found: %+v", page)
			}
			m := page.Messages[i]
			kind, _ := m["report_kind"].(string)
			summary, _ := m["summary"].(string)
			wantBody := tc.body
			if tc.p3 && tc.wantKind == "" {
				wantBody = ""
			}
			if kind != string(tc.wantKind) || summary != tc.wantSummary || m["body"] != wantBody ||
				(kind != "" && m["report_state"] != store.TaskReportReviewRequired) {
				t.Fatalf("unexpected report: %+v", m)
			}
			type preview struct {
				ID   string `json:"id"`
				Last struct {
					Body string `json:"body_excerpt"`
				} `json:"last_message"`
			}
			var list struct{ Conversations []preview }
			code := f.do(t, http.MethodGet, "/api/v1/conversations", nil, &list)
			idx := slices.IndexFunc(list.Conversations, func(p preview) bool { return p.ID == f.main.ID })
			if code != 200 || idx < 0 || list.Conversations[idx].Last.Body != tc.preview {
				t.Fatalf("list: %d %+v", code, list)
			}
			var detail struct{ Conversation preview }
			if code := f.do(t, http.MethodGet, path, nil, &detail); code != 200 || detail.Conversation.Last.Body != tc.preview {
				t.Fatalf("detail: %d %+v", code, detail)
			}
		})
	}
}

func publishApprovalReport(w *store.Writer) error {
	c, err := w.MergeCandidate(testTaskID, 1)
	if err != nil {
		return err
	}
	review := event.New(event.TaskReviewed, event.ActorSupervisor, "", map[string]any{"candidate": c, "policy_version": 1, "hard_gate_ok": true, "verified": true, "pass": true, "independent_ok": true})
	review.TaskID = c.TaskID
	stored, err := w.Append(review)
	if err != nil {
		return err
	}
	apply := func(todo *store.MergeTodo) error {
		q, err := w.MergeQueue(c.ProjectID)
		if err != nil {
			return err
		}
		_, err = w.ApplyMergeQueueChange(c.ProjectID, q.Version, store.MergeQueueChange{Entries: []store.MergeCandidate{c}, Todo: todo})
		return err
	}
	c.State = "queued"
	if err := apply(nil); err != nil {
		return err
	}
	c, err = w.MergeCandidate(testTaskID, 1)
	if err != nil {
		return err
	}
	c.State, c.ReviewSeq, c.PolicyVersion = "reviewing", stored.Seq, 1
	if err := apply(nil); err != nil {
		return err
	}
	c, err = w.MergeCandidate(testTaskID, 1)
	if err != nil {
		return err
	}
	c.State = "blocked"
	return apply(&store.MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: "review_required", Reason: "needs_review"})
}

func TestHistoricalBotTaskSummariesExcludeDiagnostics(t *testing.T) {
	f := newP3Fixture(t, filepath.Join(t.TempDir(), "hub.db"), true)
	f.write(t, func(w *store.Writer) error {
		// Reproduce an older task whose stored summary was raw Codex output.
		if _, err := w.Tx().Exec(`UPDATE auto_work SET state='done',result=? WHERE id=?`, `{"summary":"Warning: old result log\nError: old error"}`, testTaskID); err != nil {
			return err
		}
		return w.AppendTaskReport(f.main, testTaskID, "done", "Warning: old report body", "Warning: old report label", "done", false)
	})
	f.login(t)
	for _, path := range []string{"/api/v1/auto-tasks/" + testTaskID, "/api/v1/conversations", "/api/v1/conversations/" + f.main.ID, "/api/v1/conversations/" + f.main.ID + "/messages"} {
		var data json.RawMessage
		if code := f.do(t, http.MethodGet, path, nil, &data); code != 200 || strings.Contains(string(data), "Warning:") || strings.Contains(string(data), "Error:") {
			t.Fatalf("expected category-only historical report on %s: %d %s", path, code, data)
		}
	}
}
