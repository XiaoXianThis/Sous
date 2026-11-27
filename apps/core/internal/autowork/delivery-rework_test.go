package autowork

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestReworkHostRequiresHistoricalAppliedReceiptAndPhysicalLock(t *testing.T) {
	f := newMergeAuthorityFixture(t, true)
	e := f.candidateIntent("source candidate\n")
	pin := ReworkGitSource{Revision: e.Revision, IntentSeq: e.Version, Epoch: e.RuntimeEpoch,
		CheckpointSeq: e.SourceCheckpointSeq, OID: e.CandidateOID, ManifestDigest: e.ManifestDigest, TargetOID: e.SourceBaseOID}
	f.write(func(w *store.Writer) error {
		if _, err := readAppliedReworkSource(w, e.TaskID, pin); !errors.Is(err, botchat.ErrDenied) {
			t.Fatalf("accepted a source with no publication receipt: %v", err)
		}
		return w.RecordPublishEvidence(store.PublishEvidence{TaskID: e.TaskID, CandidateRev: e.Revision, IntentSeq: e.Version,
			Kind: "branch", Outcome: "applied", ObservedResultOID: e.CandidateOID, ObservedResultTreeOID: e.SourceTreeOID,
			RuntimeEpoch: e.RuntimeEpoch, ManifestDigest: e.ManifestDigest, EvidenceID: "fixture-branch-observation", ObservedAt: time.Now().UnixMilli()})
	})
	f.write(func(w *store.Writer) error {
		got, err := readAppliedReworkSource(w, e.TaskID, pin)
		if err != nil || got.CandidateOID != e.CandidateOID {
			t.Fatalf("did not resolve immutable source: %+v (%v)", got, err)
		}
		wrong := pin
		wrong.IntentSeq++
		if _, err := readAppliedReworkSource(w, e.TaskID, wrong); !errors.Is(err, botchat.ErrDenied) {
			t.Fatalf("accepted a different intent sequence: %v", err)
		}
		return nil
	})
	next := e
	next.Revision++
	if err := f.bridge.PublishAgentGitCandidate(f.ctx, next, StoreMergeHostOptions{}); !errors.Is(err, botchat.ErrDenied) {
		t.Fatalf("legacy entry point accepted a rework revision: %v", err)
	}
	opts := StoreMergeHostOptions{RuntimeHome: f.home}
	intent := store.BotReworkIntent{BotReworkRequest: store.BotReworkRequest{TaskID: next.TaskID},
		State: store.BotReworkPublishPending, NextRev: next.Revision, RuntimeEpoch: next.RuntimeEpoch}
	if err := f.bridge.PublishAgentGitRework(f.ctx, next, opts, intent, func(*store.Writer, store.BotReworkIntent, store.MergeCandidate) (ReworkGitSource, error) {
		t.Fatal("entered rework admission without a physical lock")
		return pin, nil
	}); !errors.Is(err, botchat.ErrDenied) {
		t.Fatalf("rework publication did not refuse missing physical lock: %v", err)
	}
	if got, err := readDirectDeliveryRef(f.ctx, f.dir, e.BranchRef); err != nil || got != "" {
		t.Fatalf("branch changed on refusal: %q (%v)", got, err)
	}
}

func TestReworkArtifactManifestAndBytes(t *testing.T) {
	f := newFixture(t, true)
	ctx := t.Context()
	r := *f.fakeResult(map[string][2]string{"a.txt": {"broken\n", "old artifact\n"}})
	base := strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD"))
	e := DeliveryEntry{MergeCandidate: store.MergeCandidate{TaskID: "task001", ProjectID: "proj", CopyID: "copy", TargetRef: "refs/heads/main", SourceBaseOID: base, Revision: 1, RuntimeEpoch: 1}}
	e, err := f.s.BuildGitCandidate(ctx, f.dir, "Original", e, r)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{"a.txt"}
	root, err := f.s.resultRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	report, err := f.s.VerifyGitCandidateArtifact(ctx, e.MergeCandidate, r, paths)
	if err != nil || len(report.Changes) != 1 {
		t.Fatalf("old artifact = %+v (%v)", report, err)
	}
	change := report.Changes[0]
	if body, err := readArtifact(root, r.Directory, 0, change.AfterFile, change.After, "after"); err != nil || string(body) != "old artifact\n" {
		t.Fatalf("old bytes = %q (%v)", body, err)
	}
	if _, err := f.s.VerifyGitCandidateArtifact(ctx, e.MergeCandidate, r, []string{"new.txt"}); !errors.Is(err, ErrDeliveryTreeMismatch) {
		t.Fatalf("accepted wrong checkpoint paths: %v", err)
	}
	manifest := r.Directory + "/manifest.json"
	body, err := root.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(manifest, bytes.Replace(body, []byte(`"a.txt"`), []byte(`"other.txt"`), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.VerifyGitCandidateArtifact(ctx, e.MergeCandidate, r, paths); !errors.Is(err, ErrDeliveryTreeMismatch) {
		t.Fatalf("accepted tampered manifest: %v", err)
	}
	if err := root.WriteFile(manifest, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(r.Directory+"/"+change.AfterFile, []byte("new artifact\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.VerifyGitCandidateArtifact(ctx, e.MergeCandidate, r, paths); err == nil {
		t.Fatal("accepted tampered artifact bytes")
	}
}

func TestReworkGitBranchObservationAndRetention(t *testing.T) {
	f := newFixture(t, true)
	ctx := t.Context()
	base := strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD"))
	build := func(rev int64, contents string) store.MergeCandidate {
		t.Helper()
		e := DeliveryEntry{MergeCandidate: store.MergeCandidate{TaskID: "task001", ProjectID: "proj", CopyID: "copy", TargetRef: "refs/heads/main", SourceBaseOID: base, Revision: rev, RuntimeEpoch: rev, Version: 10 * rev, SourceCheckpointSeq: 10*rev - 1}}
		built, err := f.s.BuildGitCandidate(ctx, f.dir, "Rework", e, *f.fakeResult(map[string][2]string{"a.txt": {"broken\n", contents}}))
		if err != nil {
			t.Fatal(err)
		}
		return built.MergeCandidate
	}
	old, next := build(1, "original candidate\n"), build(2, "reworked candidate\n")
	assertObservation := func(want, oid string) {
		t.Helper()
		obs, err := ObserveGitBranchIntent(ctx, f.dir, next, old.CandidateOID)
		if err != nil || obs.Outcome != want || obs.OID != oid || (want == "applied" && obs.TreeOID != next.SourceTreeOID) {
			t.Fatalf("observation = %+v (%v), want %s %s", obs, err, want, oid)
		}
		after, err := readDirectDeliveryRef(ctx, f.dir, next.BranchRef)
		if err != nil || after != oid {
			t.Fatalf("observation changed ref: %q %v", after, err)
		}
	}
	gitT(t, f.dir, "config", "core.logAllRefUpdates", "false")
	if err := PublishGitCandidate(ctx, f.dir, DeliveryEntry{MergeCandidate: old}, ""); err != nil {
		t.Fatal(err)
	}
	if err := publishReworkGitCandidate(ctx, f.dir, old, next, base); err == nil {
		t.Fatal("published without retention pin")
	}
	assertObservation("unchanged", old.CandidateOID)
	archive := reworkRetainedRef(old)
	gitT(t, f.dir, "update-ref", archive, base)
	if err := preserveReworkGitCandidate(ctx, f.dir, old, base); err == nil {
		t.Fatal("accepted mismatched archive")
	}
	if got := strings.TrimSpace(gitT(t, f.dir, "rev-parse", archive)); got != base {
		t.Fatal("overwrote mismatched archive")
	}
	gitT(t, f.dir, "update-ref", "-d", archive)
	for range 2 {
		if err := preserveReworkGitCandidate(ctx, f.dir, old, base); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, f.dir, "update-ref", next.BranchRef, base)
	assertObservation("conflict", base)
	if err := publishReworkGitCandidate(ctx, f.dir, old, next, base); !errors.Is(err, ErrDeliveryMoved) {
		t.Fatalf("wrong CAS error: %v", err)
	}
	assertObservation("conflict", base)
	gitT(t, f.dir, "update-ref", "-d", next.BranchRef)
	assertObservation("conflict", "")
	gitT(t, f.dir, "symbolic-ref", next.BranchRef, "refs/heads/main")
	if obs, err := ObserveGitBranchIntent(ctx, f.dir, next, old.CandidateOID); err == nil || obs.Outcome != "uncertain" {
		t.Fatalf("symbolic branch accepted: %+v %v", obs, err)
	}
	gitT(t, f.dir, "symbolic-ref", "--delete", next.BranchRef)
	gitT(t, f.dir, "update-ref", next.BranchRef, old.CandidateOID)
	gitT(t, f.dir, "commit", "--allow-empty", "-qm", "target advanced")
	advanced := strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD"))
	if err := publishReworkGitCandidate(ctx, f.dir, old, next, base); !errors.Is(err, ErrDeliveryMoved) {
		t.Fatalf("target drift accepted: %v", err)
	}
	gitT(t, f.dir, "update-ref", "refs/heads/main", base, advanced)
	assertObservation("unchanged", old.CandidateOID)
	// CAS without a Hub receipt, then repeated read-only recovery observations.
	if err := publishReworkGitCandidate(ctx, f.dir, old, next, base); err != nil {
		t.Fatal(err)
	}
	assertObservation("applied", next.CandidateOID)
	assertObservation("applied", next.CandidateOID)
	bad := next
	bad.SourceBaseOID = advanced
	if obs, err := ObserveGitBranchIntent(ctx, f.dir, bad, old.CandidateOID); err == nil || obs.Outcome != "uncertain" {
		t.Fatalf("bad parent accepted: %+v %v", obs, err)
	}
	gitT(t, f.dir, "reflog", "expire", "--expire=now", "--all")
	gitT(t, f.dir, "gc", "--prune=now")
	if got := gitT(t, f.dir, "show", archive+":a.txt"); got != "original candidate\n" {
		t.Fatalf("archived old bytes: %q", got)
	}
	if got := gitT(t, f.dir, "show", next.BranchRef+":a.txt"); got != "reworked candidate\n" {
		t.Fatalf("new candidate bytes: %q", got)
	}
	if got := gitT(t, f.dir, "status", "--porcelain"); got != "" {
		t.Fatalf("target worktree changed: %q", got)
	}
}
