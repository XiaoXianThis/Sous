package autowork

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func gitCandidate(t *testing.T, f *fixture, files map[string][2]string) DeliveryEntry {
	t.Helper()
	e := DeliveryEntry{MergeCandidate: store.MergeCandidate{TaskID: "task001", ProjectID: "proj", Revision: 1, TargetRef: "refs/heads/main", SourceBaseOID: strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD")), RuntimeEpoch: 1}}
	var err error
	e, err = f.s.BuildGitCandidate(t.Context(), f.dir, "Fix text", e, *f.fakeResult(files))
	if err != nil {
		t.Fatal(err)
	}
	e.Version = 1
	if err = PublishGitCandidate(t.Context(), f.dir, e, ""); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestWriteCandidateIntentBindsSourceCheckpointSequence(t *testing.T) {
	for _, git := range []bool{true, false} {
		e := fakeDeliveryEntry("a", 1)
		e.CopyID = "copy"
		if git {
			e.State = "branch_intended"
		} else {
			e.TargetRef = ""
		}
		sample := store.Checkpoint{CopyID: e.CopyID, RuntimeEpoch: e.RuntimeEpoch, CandidateRev: e.Revision, Seq: 31,
			ObservedAt: 1, ManifestDigest: strings.Repeat("d", 64), Paths: []string{"a.txt"}}
		calls := 0
		put := func(c store.MergeCandidate, version, seq int64) error {
			calls++
			if c.TaskID != e.TaskID || c.ManifestDigest == sample.ManifestDigest || version != e.Version || seq != sample.Seq || c.SourceCheckpointSeq != sample.Seq {
				t.Fatalf("wrong intent input: %+v, version=%d, seq=%d", c, version, seq)
			}
			return nil
		}
		for _, change := range []func(*store.Checkpoint){
			func(p *store.Checkpoint) { p.Seq = 0 },
			func(p *store.Checkpoint) { p.CopyID = "neighbor" },
			func(p *store.Checkpoint) { p.RuntimeEpoch++ },
			func(p *store.Checkpoint) { p.CandidateRev++ },
		} {
			bad := sample
			change(&bad)
			if _, err := WriteCandidateIntent(e, bad, put); err == nil || calls != 0 {
				t.Fatalf("bad source sample reached the writer: %+v (%v)", bad, err)
			}
		}
		bound, err := WriteCandidateIntent(e, sample, put)
		if err != nil || calls != 1 || bound.SourceCheckpointSeq != sample.Seq {
			t.Fatalf("source sample not bound: %+v (%v)", bound, err)
		}
		sample.Seq++
		if _, err := WriteCandidateIntent(bound, sample, put); err == nil || calls != 1 {
			t.Fatal("later checkpoint replaced the candidate's source")
		}
	}
}

func TestGitDeliveryPreservesUnrelatedDirtyIndexAndWorkingTree(t *testing.T) {
	f := newFixture(t, true)
	e := gitCandidate(t, f, map[string][2]string{"a.txt": {"broken\n", "fixed\n"}})
	if err := os.WriteFile(filepath.Join(f.dir, "keep.txt"), []byte("staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, f.dir, "add", "keep.txt")
	for p, body := range map[string]string{"keep.txt": "working\n", "untracked.txt": "keep me\n"} {
		if err := os.WriteFile(filepath.Join(f.dir, p), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	status := gitT(t, f.dir, "status", "--porcelain=v1")
	p, err := PrepareGitDelivery(t.Context(), f.dir, e)
	if err != nil {
		t.Fatal(err)
	}
	e.ExpectedTargetOID, e.ExpectedResultOID, e.CandidateTreeOID = p.TargetOID, p.ResultOID, p.ResultTreeOID
	if err = ApplyGitDelivery(t.Context(), f.dir, e, p); err != nil {
		t.Fatal(err)
	}
	if got := gitT(t, f.dir, "status", "--porcelain=v1"); got != status {
		t.Fatalf("status changed: %q -> %q", status, got)
	}
	if got := gitT(t, f.dir, "show", ":keep.txt"); got != "staged\n" {
		t.Fatalf("staged content changed: %q", got)
	}
	for fpath, want := range map[string]string{"a.txt": "fixed\n", "keep.txt": "working\n", "untracked.txt": "keep me\n"} {
		got, err := os.ReadFile(filepath.Join(f.dir, fpath))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v", fpath, got, err)
		}
	}
	obs, err := ObserveGitDelivery(t.Context(), f.dir, e)
	if err != nil || !obs.Applied || !slices.Equal(obs.Paths, []string{"a.txt"}) {
		t.Fatalf("observation: %+v, %v", obs, err)
	}
}

func TestGitDeliveryDirtyOverlapAndMovedTargetDoNotWrite(t *testing.T) {
	f := newFixture(t, true)
	e := gitCandidate(t, f, map[string][2]string{"a.txt": {"broken\n", "fixed\n"}, "new.txt": {"", "from agent\n"}})
	p, err := PrepareGitDelivery(t.Context(), f.dir, e)
	if err != nil {
		t.Fatal(err)
	}
	e.ExpectedTargetOID, e.ExpectedResultOID, e.CandidateTreeOID = p.TargetOID, p.ResultOID, p.ResultTreeOID
	checkOverlap := func(reason string, names ...string) {
		t.Helper()
		status := gitT(t, f.dir, "status", "--porcelain=v1")
		var overlap *DeliveryPathOverlap
		if err := ApplyGitDelivery(t.Context(), f.dir, e, p); !errors.Is(err, ErrDeliveryOverlap) || !errors.As(err, &overlap) || overlap.Reason != reason || !slices.Equal(overlap.Paths, names) {
			t.Fatalf("overlap %v: %+v (%v)", names, overlap, err)
		}
		if gitT(t, f.dir, "status", "--porcelain=v1") != status || strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD")) != e.SourceBaseOID || !ObserveGitCandidate(t.Context(), f.dir, e) {
			t.Fatal("overlap modified Git state")
		}
	}
	for _, name := range []string{"new.txt", "unrelated.txt"} {
		if err = os.WriteFile(filepath.Join(f.dir, name), []byte("user\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	checkOverlap("untracked_local_path", "new.txt")
	if err = os.WriteFile(filepath.Join(f.dir, "a.txt"), []byte("staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, f.dir, "add", "a.txt")
	checkOverlap("mixed_local_changes", "a.txt", "new.txt")
	if err = os.Remove(filepath.Join(f.dir, "new.txt")); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(f.dir, "a.txt"), []byte("unstaged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	checkOverlap("tracked_local_changes", "a.txt")
	if got := gitT(t, f.dir, "show", ":a.txt"); got != "staged\n" {
		t.Fatalf("staged content changed: %q", got)
	}
	if got, err := os.ReadFile(filepath.Join(f.dir, "a.txt")); err != nil || string(got) != "unstaged\n" {
		t.Fatalf("working content changed: %q, %v", got, err)
	}
	if obs, err := ObserveGitDelivery(t.Context(), f.dir, e); err != nil || obs.Applied || !slices.Equal(obs.Paths, p.Paths) {
		t.Fatalf("unapplied observation lost the verified plan paths: %+v, %v", obs, err)
	}
	gitT(t, f.dir, "restore", "--staged", "--worktree", "a.txt")
	gitT(t, f.dir, "commit", "--allow-empty", "-qm", "target moved")
	checkGitRefusalLeavesOriginals(t, f, e, p, ErrDeliveryMoved)
}

func checkGitRefusalLeavesOriginals(t *testing.T, f *fixture, e DeliveryEntry, p PreparedDelivery, want error) {
	t.Helper()
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(f.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	snapshot := func() []string {
		status := gitT(t, f.dir, "status", "--porcelain=v1")
		return []string{status, gitT(t, f.dir, "show-ref"), gitT(t, f.dir, "count-objects"), read(".git/index"), read("a.txt")}
	}
	before := snapshot()
	if err := ApplyGitDelivery(t.Context(), f.dir, e, p); !errors.Is(err, want) {
		t.Fatalf("expected %v: %v", want, err)
	}
	if !slices.Equal(before, snapshot()) || !ObserveGitCandidate(t.Context(), f.dir, e) {
		t.Fatal("refused write modified Git state or lost the candidate")
	}
}

func TestGitDeliveryActualResultTreeMismatchDoesNotWrite(t *testing.T) {
	f := newFixture(t, true)
	e := gitCandidate(t, f, map[string][2]string{"a.txt": {"broken\n", "fixed\n"}})
	p, err := PrepareGitDelivery(t.Context(), f.dir, e)
	if err != nil {
		t.Fatal(err)
	}
	wrong := strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD^{tree}"))
	if wrong == p.ResultTreeOID {
		t.Fatal("fixture did not change the result tree")
	}
	e.ExpectedTargetOID, e.ExpectedResultOID, e.CandidateTreeOID = p.TargetOID, p.ResultOID, wrong
	checkGitRefusalLeavesOriginals(t, f, e, p, ErrDeliveryTreeMismatch)
	// Even if both messages agree on the claimed tree, the commit object's
	// actual tree must match before review or apply can trust it.
	p.ResultTreeOID = wrong
	checkGitRefusalLeavesOriginals(t, f, e, p, ErrDeliveryTreeMismatch)
	if hard, independent, _ := ReviewProspectiveGitDelivery(t.Context(), f.dir, e.TaskID, "goal", "criteria", Model{}, p); hard || independent {
		t.Fatal("review accepted a different result tree")
	}
}

func TestGitDeliveryConflictDoesNotChangeAnyOriginal(t *testing.T) {
	f := newFixture(t, true)
	e := gitCandidate(t, f, map[string][2]string{"a.txt": {"broken\n", "fixed\n"}})
	if err := os.WriteFile(filepath.Join(f.dir, "a.txt"), []byte("different\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, f.dir, "commit", "-qam", "target edit")
	beforeRefs := gitT(t, f.dir, "show-ref")
	beforeObjects := gitT(t, f.dir, "count-objects")
	beforeIndex, err := os.ReadFile(filepath.Join(f.dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = PrepareGitDelivery(t.Context(), f.dir, e)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("expected merge conflict: %v", err)
	}
	afterIndex, err := os.ReadFile(filepath.Join(f.dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(beforeIndex, afterIndex) || beforeRefs != gitT(t, f.dir, "show-ref") || beforeObjects != gitT(t, f.dir, "count-objects") || gitT(t, f.dir, "status", "--porcelain") != "" {
		t.Fatal("conflict modified originals")
	}
}

func TestAgentDeliveryBranchKeepsFullTaskIdentity(t *testing.T) {
	a, b := AgentDeliveryBranch("Repeated title", "01AAAA000000"), AgentDeliveryBranch("Repeated title", "01BBBB000000")
	if a == b || !validBranch.MatchString(a) || !validBranch.MatchString(b) {
		t.Fatalf("ambiguous refs %q %q", a, b)
	}
}

func TestGitCandidateRejectsWrongBaseAndReworkUsesCAS(t *testing.T) {
	f := newFixture(t, true)
	e := gitCandidate(t, f, map[string][2]string{"a.txt": {"broken\n", "fixed\n"}})
	e.Revision++
	if _, err := f.s.BuildGitCandidate(t.Context(), f.dir, "Fix text", e, *f.fakeResult(map[string][2]string{"a.txt": {"dirty\n", "second\n"}})); err == nil {
		t.Fatal("accepted another base as the pinned tree")
	}
	prior := e.CandidateOID
	e, err := f.s.BuildGitCandidate(t.Context(), f.dir, "Fix text", e, *f.fakeResult(map[string][2]string{"a.txt": {"broken\n", "second\n"}}))
	if err != nil {
		t.Fatal(err)
	}
	gitT(t, f.dir, "update-ref", e.BranchRef, e.SourceBaseOID, prior)
	if err = PublishGitCandidate(t.Context(), f.dir, e, prior); err == nil {
		t.Fatal("overwrote an external branch edit")
	}
	if got := strings.TrimSpace(gitT(t, f.dir, "rev-parse", e.BranchRef)); got != e.SourceBaseOID {
		t.Fatal("external branch moved")
	}
}

func TestPlainDeliveryProtectsOriginalsAndProvesBackup(t *testing.T) {
	f := newFixture(t, false)
	plan, err := f.s.PreparePlainDelivery(*f.fakeResult(map[string][2]string{"a.txt": {"broken\n", "fixed\n"}, "nested/new.txt": {"", "entry\n"}}))
	if err != nil {
		t.Fatal(err)
	}
	e := fakeDeliveryEntry("plain", 1)
	e.TargetRef, e.SourceBaseOID, e.CandidateOID, e.SourceTreeOID, e.BranchRef = "", "", "", "", ""
	e.ManifestDigest, e.State = plan.ManifestDigest(), MergeApplying
	backup := filepath.Join(t.TempDir(), "backup")
	stripped := e
	stripped.BranchRef = "refs/heads/sous/kept-a"
	if err = ApplyPlainDelivery(t.Context(), f.dir, backup, stripped, plan); err == nil {
		t.Fatal("plain write-back accepted a candidate with a Git branch")
	}
	if _, err = os.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid candidate touched backup")
	}
	if err = os.WriteFile(filepath.Join(f.dir, "a.txt"), []byte("user\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var overlap *DeliveryPathOverlap
	if err = ApplyPlainDelivery(t.Context(), f.dir, backup, e, plan); !errors.Is(err, ErrDeliveryOverlap) || !errors.As(err, &overlap) || overlap.Reason != "original_changed" || !slices.Equal(overlap.Paths, []string{"a.txt"}) {
		t.Fatalf("overlap was not reported: %+v (%v)", overlap, err)
	}
	if _, err = os.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("overlap touched backup")
	}
	if got, err := os.ReadFile(filepath.Join(f.dir, "a.txt")); err != nil || string(got) != "user\n" {
		t.Fatalf("overlap clobbered the original: %q (%v)", got, err)
	}
	if err = os.WriteFile(filepath.Join(f.dir, "unrelated.txt"), []byte("user file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(f.dir, "a.txt"), []byte("broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err = ApplyPlainDelivery(t.Context(), f.dir, backup, e, plan); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(f.dir, "unrelated.txt")); err != nil || string(got) != "user file\n" {
		t.Fatalf("write-back replaced an unrelated path: %q (%v)", got, err)
	}
	obs, err := ObservePlainDelivery(f.dir, backup, e, plan)
	if err != nil || !obs.Applied || !slices.Equal(obs.Paths, []string{"a.txt", "nested/new.txt"}) {
		t.Fatalf("backup evidence: %+v %v", obs, err)
	}
	if obs, err = ObservePlainDelivery(f.dir, backup, stripped, plan); !errors.Is(err, ErrDeliveryUncertain) || obs.Applied {
		t.Fatalf("plain backup proved a candidate with a Git branch: %+v %v", obs, err)
	}
	if err = os.WriteFile(filepath.Join(backup, "files", "a.txt"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if obs, err = ObservePlainDelivery(f.dir, backup, e, plan); err == nil || obs.Applied {
		t.Fatalf("accepted changed backup: %+v %v", obs, err)
	}
}

func TestProspectiveReviewHardGateRunsBeforeModel(t *testing.T) {
	f := newFixture(t, true)
	e := gitCandidate(t, f, map[string][2]string{"scripts/check.sh": {"", "exit 0\n"}})
	p, err := PrepareGitDelivery(t.Context(), f.dir, e)
	if err != nil {
		t.Fatal(err)
	}
	hard, ok, reason := ReviewProspectiveGitDelivery(t.Context(), f.dir, e.TaskID, "goal", "criteria", Model{}, p)
	if hard || ok || !strings.Contains(reason, "scripts/check.sh") {
		t.Fatalf("hard gate: %v %v %s", hard, ok, reason)
	}
}

type fakeDeliveryQueue struct {
	mu    sync.Mutex
	v     DeliveryQueueView
	steps map[string]struct {
		hash   string
		result OrderDeliveryResult
	}
	notes      []DeliveryNotice
	evidence   []*store.PublishEvidence
	failFinish bool
}

func fakeDeliveryEntry(id string, seq int64) DeliveryEntry {
	hash := strings.Repeat("a", 40)
	return DeliveryEntry{MergeCandidate: store.MergeCandidate{TaskID: id, ProjectID: "proj", Revision: 1, ReadySeq: seq, State: MergeQueued, Version: 1,
		TargetRef: "refs/heads/main", SourceBaseOID: hash, CandidateOID: hash, SourceTreeOID: strings.Repeat("b", 40), BranchRef: "refs/heads/sous/kept-" + id,
		ManifestDigest: strings.Repeat("0", 64), RuntimeEpoch: 1}, PhysicalKey: "physical", DirectoryEpoch: "grant"}
}

func (s *fakeDeliveryQueue) ReadMergeQueue(_ context.Context, project string) (DeliveryQueueView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if project != "proj" {
		return DeliveryQueueView{}, nil
	}
	return DeliveryQueueView{Version: s.v.Version, Entries: slices.Clone(s.v.Entries)}, nil
}
func (s *fakeDeliveryQueue) ReplayDeliveryOrder(_ context.Context, step DeliveryOrderStep) (OrderDeliveryResult, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.steps[step.Authority.StepKey]
	if ok && prev.hash != step.ArgsHash {
		return OrderDeliveryResult{}, false, botchat.ErrDenied
	}
	return prev.result, ok, nil
}
func (s *fakeDeliveryQueue) WriteMergeQueue(_ context.Context, _ string, version int64, c DeliveryQueueChange) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.v.Version != version {
		return 0, ErrQueueChanged
	}
	for _, e := range c.Entries {
		if s.failFinish && e.State == MergeApplied {
			return 0, errors.New("ack lost")
		}
		i := slices.IndexFunc(s.v.Entries, func(p DeliveryEntry) bool { return p.TaskID == e.TaskID })
		if i < 0 || s.v.Entries[i].Version != e.Version {
			return 0, ErrQueueChanged
		}
	}
	for _, e := range c.Entries {
		i := slices.IndexFunc(s.v.Entries, func(p DeliveryEntry) bool { return p.TaskID == e.TaskID })
		s.v.Version++
		e.Version = s.v.Version
		s.v.Entries[i] = e
	}
	if c.Order != nil {
		if s.steps == nil {
			s.steps = make(map[string]struct {
				hash   string
				result OrderDeliveryResult
			})
		}
		s.steps[c.Order.Authority.StepKey] = struct {
			hash   string
			result OrderDeliveryResult
		}{c.Order.ArgsHash, OrderDeliveryResult{s.v.Version, c.Entries[0].State}}
	}
	if c.Notice != nil {
		s.notes = append(s.notes, *c.Notice)
	}
	if c.Evidence != nil {
		s.evidence = append(s.evidence, c.Evidence)
	}
	return s.v.Version, nil
}

type fakeDeliveryHost struct {
	preflight, reviews, apply                  int
	authorization, hard, verified, independent bool
	applied, moveOnce                          bool
	applyErr                                   error
	entered, release                           chan struct{}
}

func (*fakeDeliveryHost) LockDelivery(context.Context, DeliveryEntry) (func(), error) {
	return func() {}, nil
}
func (f *fakeDeliveryHost) PreflightDelivery(_ context.Context, _ DeliveryEntry) (PreparedDelivery, error) {
	f.preflight++
	return PreparedDelivery{TargetOID: strings.Repeat("a", 40), ResultOID: strings.Repeat("b", 40), ResultTreeOID: strings.Repeat("c", 40), Paths: []string{"a.txt"}}, nil
}
func (f *fakeDeliveryHost) ReviewDelivery(_ context.Context, e DeliveryEntry, p PreparedDelivery) (DeliveryReview, error) {
	f.reviews++
	if f.entered != nil {
		close(f.entered)
		<-f.release
	}
	return DeliveryReview{Candidate: deliveryCandidatePin(e, p), Seq: int64(f.reviews), PolicyVersion: 1,
		HardGateOK: f.hard, Verified: f.verified, IndependentOK: f.independent}, nil
}
func (f *fakeDeliveryHost) WithApplyAuthority(_ context.Context, _ DeliveryEntry, _ PreparedDelivery, _ DeliveryReview, fn func() error) error {
	if !f.authorization {
		return botchat.ErrDenied
	}
	return fn()
}
func (f *fakeDeliveryHost) ApplyDelivery(_ context.Context, _ DeliveryEntry, _ PreparedDelivery) error {
	f.apply++
	if f.moveOnce {
		f.moveOnce = false
		return ErrDeliveryMoved
	}
	if f.applyErr != nil {
		return f.applyErr
	}
	f.applied = true
	return nil
}
func (f *fakeDeliveryHost) ObserveDelivery(_ context.Context, _ DeliveryEntry) (DeliveryObservation, error) {
	return DeliveryObservation{Applied: f.applied, Paths: []string{"a.txt"}}, nil
}

func TestMergeQueueOrderingDependenciesAndReplay(t *testing.T) {
	a, b, c := fakeDeliveryEntry("a", 1), fakeDeliveryEntry("b", 2), fakeDeliveryEntry("c", 3)
	db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{a, b, c}}}
	q := NewMergeQueue(db, nil)
	head := ""
	deps := []DeliveryDependency{{TaskID: "b", Needs: NeedsMerged}}
	auth := DeliveryOrderAuthority{BotID: "lead:proj", ProjectID: "proj", StepKey: "1"}
	args := OrderDeliveryArgs{TaskID: "c", QueueVersion: 1, AfterTaskID: &head, DependsOn: &deps}
	out, err := q.OrderDelivery(t.Context(), auth, args)
	if err != nil {
		t.Fatal(err)
	}
	if replay, err := q.OrderDelivery(t.Context(), auth, args); err != nil || replay != out {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	if next, _ := nextDelivery(db.v); next.TaskID != "a" {
		t.Fatalf("dependency failed to fence explicitly first candidate: %s", next.TaskID)
	}
	db.v.Entries[1].State = MergeApplied
	if next, _ := nextDelivery(db.v); next.TaskID != "c" {
		t.Fatalf("explicit rank ignored: %s", next.TaskID)
	}
	db.v.Entries[1].State = MergeQueued
	cycle := []DeliveryDependency{{TaskID: "c", Needs: NeedsArtifact}}
	auth.StepKey = "2"
	if _, err = q.OrderDelivery(t.Context(), auth, OrderDeliveryArgs{TaskID: "b", QueueVersion: out.QueueVersion, DependsOn: &cycle}); err == nil {
		t.Fatal("accepted cycle")
	}
	auth.ProjectID = "other"
	if _, err = q.OrderDelivery(t.Context(), auth, OrderDeliveryArgs{TaskID: "c", AfterTaskID: &head}); err == nil {
		t.Fatal("allowed cross-project order")
	}
}

func TestOrderDeliveryToolOnlyAcceptsDataForItsProject(t *testing.T) {
	a, b := fakeDeliveryEntry("a", 1), fakeDeliveryEntry("b", 2)
	db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{a, b}}}
	q := NewMergeQueue(db, nil)
	auth := DeliveryOrderAuthority{BotID: "lead:proj", ProjectID: "proj", StepKey: "step"}
	for _, raw := range []string{
		`{"task_id":"other-project-candidate","queue_version":1,"after_task_id":""}`,
		`{"task_id":"b","queue_version":1,"depends_on":[{"task_id":"other-project-candidate","needs":"artifact_ready"}]}`,
		`{"task_id":"b","queue_version":1,"after_task_id":"","project_id":"other"}`,
		`{"task_id":"b","queue_version":1,"after_task_id":"","force":true}`,
		`{"task_id":"b","queue_version":1,"after_task_id":"","approval_id":"fake"}`,
	} {
		if _, err := q.CallOrderDelivery(t.Context(), auth, []byte(raw)); err == nil {
			t.Fatalf("tool accepted unauthorized data: %s", raw)
		}
	}
	if db.v.Version != 1 || len(db.steps) != 0 {
		t.Fatal("rejected data changed the queue or recorded a step")
	}
	raw := []byte(`{"task_id":"b","queue_version":1,"after_task_id":""}`)
	out, err := q.CallOrderDelivery(t.Context(), auth, raw)
	if err != nil || out.MergeState != MergeQueued || len(db.steps) != 1 || len(db.evidence) != 0 || len(db.notes) != 0 {
		t.Fatalf("ordering did more than rank: %+v, %v", out, err)
	}
	if e, ok := nextDelivery(db.v); !ok || e.TaskID != "b" || e.ManualApprovalID != "" || e.ReviewSeq != 0 {
		t.Fatalf("order granted merge authority or did not rank: %+v", e)
	}
	if again, err := q.CallOrderDelivery(t.Context(), auth, raw); err != nil || again != out {
		t.Fatalf("tool step replay: %+v (%v)", again, err)
	}
}

func TestMergeQueueArbitratesHumanAndAutomaticWork(t *testing.T) {
	db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{fakeDeliveryEntry("a", 1)}}}
	host := &fakeDeliveryHost{authorization: true, hard: true, verified: true, independent: true, entered: make(chan struct{}), release: make(chan struct{})}
	q := NewMergeQueue(db, host)
	done := make(chan error, 1)
	go func() { _, err := q.RunNext(t.Context(), "proj"); done <- err }()
	<-host.entered
	v, _ := db.ReadMergeQueue(t.Context(), "proj")
	if err := q.RequestManualDelivery(t.Context(), "proj", "a", 1, v.Version, "auth"); !errors.Is(err, botchat.ErrDenied) {
		t.Fatalf("human raced active run: %v", err)
	}
	if ran, err := q.RunNext(t.Context(), "proj"); ran || err != nil {
		t.Fatalf("parallel merge: %v %v", ran, err)
	}
	close(host.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if host.apply != 1 || len(db.notes) != 1 {
		t.Fatalf("apply/notice counts: %d, %d", host.apply, len(db.notes))
	}
}

func TestMergeNoticeIsPiggybackedToOtherLiveAgentsOnce(t *testing.T) {
	e := fakeDeliveryEntry("parent", 1)
	live := store.AgentRef{ID: "live", TaskID: "sibling", ProjectID: "proj", ConversationID: "conv", State: "running"}
	self := store.AgentRef{ID: "self", TaskID: e.TaskID, ProjectID: "proj", ConversationID: "conv", State: "running"}
	ended := store.AgentRef{ID: "old", TaskID: "old", ProjectID: "proj", ConversationID: "old-conv", State: "ended"}
	foreign := store.AgentRef{ID: "foreign", TaskID: "else", ProjectID: "other", ConversationID: "other-conv", State: "running"}
	note := DeliveryNotice{Kind: "merged", TargetOID: strings.Repeat("b", 40), Paths: []string{"a.txt"}, PathCount: 1}
	agents := []store.AgentRef{live, self, ended, foreign, live}
	out := MergeNotifications(e, note, agents)
	replay := MergeNotifications(e, note, agents)
	if len(out) != 1 || len(replay) != 1 || out[0].AgentID != "live" || out[0].Mode != store.DeliveryPiggyback || out[0].Key != replay[0].Key {
		t.Fatalf("unexpected delivery notices: %+v %+v", out, replay)
	}
}

func TestMergeQueueGatesRequireIntersection(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		auth, hard, verified, review bool
	}{
		{"revoked", false, true, true, true}, {"hard rule", true, false, true, true}, {"not verified", true, true, false, true}, {"review refused", true, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{fakeDeliveryEntry("a", 1)}}}
			host := &fakeDeliveryHost{authorization: tc.auth, hard: tc.hard, verified: tc.verified, independent: tc.review}
			q := NewMergeQueue(db, host)
			_, _ = q.RunNext(t.Context(), "proj")
			if host.apply != 0 || db.v.Entries[0].State != MergeBlocked || len(db.notes) != 1 || db.notes[0].Kind != "needs_user" || db.notes[0].Reason != map[bool]string{true: "needs_review", false: "review_failed"}[tc.review] {
				t.Fatalf("gate allowed write: %+v", db.v.Entries[0])
			}
		})
	}
}

type ownerGatedTestHost struct{ *fakeDeliveryHost }

func (*ownerGatedTestHost) automaticMergeAllowed(context.Context, DeliveryEntry, DeliveryReview) (bool, error) {
	return false, nil
}

type plainRefreshTestHost struct {
	fakeDeliveryHost
	reviewErr error
}

func (h *plainRefreshTestHost) PreflightDelivery(context.Context, DeliveryEntry) (PreparedDelivery, error) {
	return PreparedDelivery{Paths: []string{"a.txt"}}, nil
}

func (h *plainRefreshTestHost) ReviewDelivery(ctx context.Context, e DeliveryEntry, p PreparedDelivery) (DeliveryReview, error) {
	r, err := h.fakeDeliveryHost.ReviewDelivery(ctx, e, p)
	r.RequireIndependent = true
	if h.reviewErr != nil {
		return r, h.reviewErr
	}
	return r, err
}

func TestPlainReviewRefreshQueueNeverWritesAndReportsActualBlock(t *testing.T) {
	for _, tc := range []struct {
		name         string
		independent  bool
		err          error
		code, reason string
		approval     bool
	}{
		{"pass", true, nil, "review_required", "needs_review", true},
		{"veto", false, nil, "review_failed", "review_failed", true},
		{"changed original", true, &DeliveryPathOverlap{Paths: []string{"a.txt"}, Reason: "original_changed"}, "user_changes_overlap", "original_changed", false},
		{"policy changed", true, botchat.ErrStaleVersion, "authorization_changed", "needs_review", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := fakeDeliveryEntry("a", 1)
			e.TargetRef, e.SourceBaseOID, e.SourceTreeOID, e.CandidateOID, e.BranchRef = "", "", "", "", ""
			e.Version, e.ManualReviewAfter = 2, 2
			db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 2, Entries: []DeliveryEntry{e}}}
			host := &plainRefreshTestHost{fakeDeliveryHost: fakeDeliveryHost{authorization: true, hard: true, verified: true, independent: tc.independent}, reviewErr: tc.err}
			if ran, err := NewMergeQueue(db, host).RunNext(t.Context(), "proj"); !ran || err != nil {
				t.Fatalf("run=%t err=%v", ran, err)
			}
			got := db.v.Entries[0]
			if got.State != MergeBlocked || got.BlockedCode != tc.code || got.ManifestDigest != e.ManifestDigest || got.Revision != e.Revision || host.apply != 0 || (got.ReviewSeq > 0) != tc.approval || len(db.notes) != 1 || db.notes[0].Reason != tc.reason {
				t.Fatalf("unexpected refresh: candidate=%+v apply=%d notices=%+v", got, host.apply, db.notes)
			}
		})
	}
}

func TestMergeQueueRetryReviewIsManualOnlyEvenWithAutomaticAuthority(t *testing.T) {
	e := fakeDeliveryEntry("a", 2)
	e.Version, e.ManualReviewAfter, e.RetryReviewAfter = 2, 2, 2
	db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 2, Entries: []DeliveryEntry{e}}}
	host := &fakeDeliveryHost{authorization: true, hard: true, verified: true, independent: true}
	if ran, err := NewMergeQueue(db, host).RunNext(t.Context(), "proj"); !ran || err != nil {
		t.Fatalf("queue run = %v, %v", ran, err)
	}
	got := db.v.Entries[0]
	if host.apply != 0 || got.State != MergeBlocked || got.BlockedCode != "review_required" ||
		got.ExpectedTargetOID == "" || got.CandidateTreeOID == "" || got.CandidateOID != e.CandidateOID || got.Revision != e.Revision {
		t.Fatalf("retry must only present a fresh approval pin: %+v, apply=%d", got, host.apply)
	}
}

func TestMergeQueuePinsVerifiedProspectiveTreeForUserReview(t *testing.T) {
	e := fakeDeliveryEntry("a", 1)
	e.SourceTreeOID = strings.Repeat("d", 40)
	for _, verified := range []bool{false, true} {
		db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e}}}
		host := &ownerGatedTestHost{&fakeDeliveryHost{authorization: true, hard: true, verified: verified, independent: true}}
		if ran, err := NewMergeQueue(db, host).RunNext(t.Context(), "proj"); !ran || err != nil {
			t.Fatalf("queue run = %v, %v", ran, err)
		}
		got := db.v.Entries[0]
		if got.State != MergeBlocked || got.Revision != e.Revision || host.apply != 0 || len(db.notes) != 1 || db.notes[0].Reason != "needs_review" {
			t.Fatalf("did not stop for manual review: %+v, notices=%+v", got, db.notes)
		}
		if verified && (got.CandidateTreeOID != strings.Repeat("c", 40) || got.ExpectedTargetOID != strings.Repeat("a", 40) || got.PolicyVersion != 1 || got.ReviewSeq != 1) ||
			!verified && (got.CandidateTreeOID != "" || got.ExpectedTargetOID != "") {
			t.Fatalf("incorrect user approval pins: %+v", got)
		}
	}
}

func TestDetachedGitDeliveryPublishesOnlyCandidateAndBlocksApply(t *testing.T) {
	f := newFixture(t, true)
	base := strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD"))
	gitT(t, f.dir, "checkout", "--detach", "-q", base)
	e := fakeDeliveryEntry("task001", 1)
	e.TargetRef, e.SourceBaseOID, e.Version = localrun.AgentCopyDetachedTarget, base, 0
	e, err := f.s.BuildGitCandidate(t.Context(), f.dir, "Retained detached result", e, *f.fakeResult(map[string][2]string{"a.txt": {"broken\n", "fixed\n"}}))
	if err != nil {
		t.Fatal(err)
	}
	e.Version = 1
	if err := PublishGitCandidate(t.Context(), f.dir, e, ""); err != nil {
		t.Fatal(err)
	}
	e.State = MergeQueued
	db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e}}}
	host := &fakeDeliveryHost{authorization: true, hard: true, verified: true, independent: true}
	if ran, err := NewMergeQueue(db, host).RunNext(t.Context(), "proj"); !ran || err != nil {
		t.Fatalf("queue run = %v, %v", ran, err)
	}
	got := db.v.Entries[0]
	if got.State != MergeBlocked || got.CandidateTreeOID != "" || got.ExpectedTargetOID != "" || host.preflight != 0 || host.apply != 0 ||
		len(db.notes) != 1 || db.notes[0].Reason != "needs_review" || !ObserveGitCandidate(t.Context(), f.dir, e) {
		t.Fatalf("detached candidate must be retained without approval pins or write-back: %+v, notices=%+v", got, db.notes)
	}
	// A caller cannot bypass the queue, even with internally consistent OIDs.
	p := PreparedDelivery{TargetOID: base, ResultOID: e.CandidateOID, ResultTreeOID: e.SourceTreeOID, Paths: []string{"a.txt"}}
	e.ExpectedTargetOID, e.ExpectedResultOID, e.CandidateTreeOID = p.TargetOID, p.ResultOID, p.ResultTreeOID
	if _, err := PrepareGitDelivery(t.Context(), f.dir, e); !errors.Is(err, localrun.ErrAgentDetachedHead) {
		t.Fatalf("direct preflight accepted detached target: %v", err)
	}
	if err := ApplyGitDelivery(t.Context(), f.dir, e, p); !errors.Is(err, localrun.ErrAgentDetachedHead) {
		t.Fatalf("direct write-back accepted detached target: %v", err)
	}
	if obs, err := ObserveGitDelivery(t.Context(), f.dir, e); obs.Applied || !errors.Is(err, localrun.ErrAgentDetachedHead) {
		t.Fatalf("recovery acknowledged a detached write-back: %+v, %v", obs, err)
	}
	if head := strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD")); head != base || gitT(t, f.dir, "status", "--porcelain") != "" {
		t.Fatalf("detached source was changed: %s", head)
	}
}

func TestMergeQueuePreservesOverlapDetailInTodo(t *testing.T) {
	e := fakeDeliveryEntry("a", 1)
	e.BranchRef = "refs/heads/sous/kept-a"
	db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e}}}
	host := &fakeDeliveryHost{authorization: true, hard: true, verified: true, independent: true,
		applyErr: &DeliveryPathOverlap{Paths: []string{"a.txt"}, Reason: "tracked_local_changes"}}
	q := NewMergeQueue(db, host)
	if ran, err := q.RunNext(t.Context(), "proj"); !ran || err != nil {
		t.Fatalf("queue run: %v, %v", ran, err)
	}
	if db.v.Entries[0].State != MergeBlocked || db.v.Entries[0].BranchRef != e.BranchRef || len(db.evidence) != 1 || db.evidence[0].Outcome != "conflict" {
		t.Fatalf("overlap did not retain the candidate and record a no-write outcome: %+v", db.v.Entries[0])
	}
	if len(db.notes) != 1 || db.notes[0].Kind != "needs_user" || db.notes[0].Code != "user_changes_overlap" || db.notes[0].Reason != "tracked_local_changes" || db.notes[0].PathCount != 1 || !slices.Equal(db.notes[0].Paths, []string{"a.txt"}) {
		t.Fatalf("overlap todo: %+v", db.notes)
	}
}

func TestMergeQueueUncertaintyListsPossiblePathsAndFencesProject(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		e := fakeDeliveryEntry("a", 1)
		e.BranchRef = "refs/heads/sous/kept-a"
		if recovery {
			e.State = MergeApplying
		}
		db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e, fakeDeliveryEntry("b", 2)}}}
		host := &fakeDeliveryHost{authorization: true, hard: true, verified: true, independent: true, applyErr: ErrDeliveryUncertain}
		q := NewMergeQueue(db, host)
		reason, attempts := "writeback_not_confirmed", 1
		if recovery {
			reason, attempts = "recovery_evidence_incomplete", 0
			if err := q.RecoverProject(t.Context(), "proj"); err != nil {
				t.Fatal(err)
			}
		} else if ran, err := q.RunNext(t.Context(), "proj"); !ran || !errors.Is(err, ErrDeliveryUncertain) {
			t.Fatalf("queue run: %v, %v", ran, err)
		}
		if ran, err := q.RunNext(t.Context(), "proj"); ran || err != nil || host.apply != attempts {
			t.Fatalf("uncertainty allowed another effect: %v, %v, %d", ran, err, host.apply)
		}
		if db.v.Entries[0].State != MergeUncertain || db.v.Entries[0].BranchRef != e.BranchRef || len(db.evidence) != 0 {
			t.Fatalf("uncertainty did not retain the candidate without inventing evidence: %+v", db.v.Entries[0])
		}
		if len(db.notes) != 1 || db.notes[0].Code != "apply_uncertain" || db.notes[0].Reason != reason || db.notes[0].PathCount != 1 || !slices.Equal(db.notes[0].Paths, []string{"a.txt"}) {
			t.Fatalf("uncertainty todo: %+v", db.notes)
		}
	}
}

func TestMergeTodoReasonsOnlyPersistControlledCodes(t *testing.T) {
	for _, code := range []string{"tracked_local_changes", "untracked_local_path", "mixed_local_changes", "local_path_already_exists", "original_changed"} {
		if got := deliveryOverlapReason(code); got != code {
			t.Fatalf("overlap reason %q became %q", code, got)
		}
	}
	if reason := deliveryOverlapReason("raw Git error /host/private.txt"); reason != "" {
		t.Fatalf("free text became a reason: %q", reason)
	}
	for _, code := range []string{"apply_uncertain", "unverified_candidate", "preflight_failed", "review_failed"} {
		if reason := deliveryTodoReason(code); reason != "" {
			t.Fatalf("general code %q became a reason: %q", code, reason)
		}
	}
}

func TestMergeTodoPathsRejectUnsafeAndKeepFullCount(t *testing.T) {
	e := fakeDeliveryEntry("a", 1)
	e.State = MergeReviewing
	db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e}}}
	q := NewMergeQueue(db, nil)
	paths := []string{"/absolute", "../escape", "src/../escape", "src/f000.go"}
	for i := maxWarningPaths; i >= 0; i-- {
		paths = append(paths, fmt.Sprintf("src/f%03d.go", i))
	}
	if err := q.blockWithPaths(t.Context(), e, MergeReviewing, MergeConflict, "merge_conflict", paths); err != nil {
		t.Fatal(err)
	}
	n := db.notes[0]
	if n.Reason != "conflict" || n.PathCount != 101 || len(n.Paths) != 100 || n.Paths[0] != "src/f000.go" || n.Paths[99] != "src/f099.go" {
		t.Fatalf("unexpected reason or path projection: %+v", n)
	}
}

func TestWithBotMergeAuthorityRejectsManualApproval(t *testing.T) {
	f := newBotWorkFixture(t)
	if !f.bridge.enabled() {
		t.Fatal("fixture must enable the bot bridge")
	}
	e := fakeDeliveryEntry("a", 1)
	e.ManualApprovalID = "owner-decision"
	p := PreparedDelivery{ResultTreeOID: strings.Repeat("c", 40)}
	e.ManualApprovalTreeOID = p.ResultTreeOID
	review := DeliveryReview{Seq: 1, PolicyVersion: 1, HardGateOK: true, Verified: true, IndependentOK: true}
	called := false
	err := f.bridge.WithBotMergeAuthority(t.Context(), e, p, review, func() error {
		called = true
		return nil
	})
	if !errors.Is(err, botchat.ErrDenied) || called {
		t.Fatalf("automatic authority accepted a manual approval: %v, apply called=%v", err, called)
	}
}

type fakeManualApprovalWriter struct {
	fact       botchat.ManualMergeApproval
	consumeErr error
}

func (w *fakeManualApprovalWriter) ManualMergeApproval(id string) (botchat.ManualMergeApproval, error) {
	if id != w.fact.ID {
		return botchat.ManualMergeApproval{}, store.ErrNotFound
	}
	return w.fact, nil
}

func (w *fakeManualApprovalWriter) ConsumeManualMergeApproval(id, mergeEntryID string) error {
	if w.consumeErr != nil {
		return w.consumeErr
	}
	if id != w.fact.ID || w.fact.ConsumedBy != "" {
		return store.ErrBotConflict
	}
	w.fact.ConsumedBy = mergeEntryID
	return nil
}

type fakeManualDeliveryHost struct {
	*fakeDeliveryHost
	approval                fakeManualApprovalWriter
	failCommit, staleReview bool
	writes                  int
	consumes                int
}

func (f *fakeManualDeliveryHost) PreflightDelivery(ctx context.Context, e DeliveryEntry) (PreparedDelivery, error) {
	p, err := f.fakeDeliveryHost.PreflightDelivery(ctx, e)
	if e.TargetRef == "" {
		p.TargetOID, p.ResultOID, p.ResultTreeOID = "", "", ""
	}
	return p, err
}

func (f *fakeManualDeliveryHost) ReviewDelivery(ctx context.Context, e DeliveryEntry, p PreparedDelivery) (DeliveryReview, error) {
	review, err := f.fakeDeliveryHost.ReviewDelivery(ctx, e, p)
	if f.staleReview {
		review.Candidate.TargetOID = strings.Repeat("d", 40)
	}
	return review, err
}

func (f *fakeManualDeliveryHost) WithApplyAuthority(_ context.Context, e DeliveryEntry, p PreparedDelivery, review DeliveryReview, apply func() error) error {
	const entryID = "journal-entry"
	return withManualMergeApproval(e, p, review, entryID, func(fn func(ManualMergeApprovalWriter) error) error {
		f.writes++
		staged := f.approval
		if err := fn(&staged); err != nil {
			return err
		}
		if f.failCommit {
			return errors.New("approval commit failed")
		}
		if f.approval.fact.ConsumedBy != staged.fact.ConsumedBy {
			f.consumes++
		}
		f.approval = staged
		return nil
	}, func() error {
		if f.approval.fact.ConsumedBy != entryID {
			return errors.New("apply began before the approval committed")
		}
		return apply()
	})
}

func fakeManualDelivery() (DeliveryEntry, *fakeManualDeliveryHost) {
	e := fakeDeliveryEntry("a", 1)
	e.BranchRef, e.CandidateOID = "refs/heads/sous/kept-a", strings.Repeat("a", 40)
	e.ManualApprovalID, e.ManualApprovalTargetOID, e.ManualApprovalTreeOID = "owner-decision", strings.Repeat("a", 40), strings.Repeat("c", 40)
	fact := botchat.ManualMergeApproval{ID: e.ManualApprovalID, Actor: botchat.Actor{Kind: botchat.ActorUser, ID: "user"},
		ProjectID: e.ProjectID, TaskID: e.TaskID, Revision: e.Revision, PolicyRev: 1, TargetRef: e.TargetRef,
		TargetOID: e.ManualApprovalTargetOID, CandidateOID: e.CandidateOID, CandidateTreeOID: e.ManualApprovalTreeOID}
	return e, &fakeManualDeliveryHost{fakeDeliveryHost: &fakeDeliveryHost{hard: true, verified: true, independent: true}, approval: fakeManualApprovalWriter{fact: fact}}
}

func TestGitDeliveryRefusesInvalidTargets(t *testing.T) {
	for _, tc := range []struct{ name, ref string }{
		{"detached", localrun.AgentCopyDetachedTarget},
		{"empty-git-target", ""},
		{"tag", "refs/tags/main"},
		{"remote", "refs/remotes/origin/main"},
		{"empty-branch", "refs/heads/"},
		{"reserved", "refs/heads/sous/main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			e, host := fakeManualDelivery()
			e.TargetRef, host.approval.fact.TargetRef = tc.ref, tc.ref
			host.authorization, host.independent = true, true
			for _, manual := range []bool{false, true} {
				queued := e
				if !manual {
					queued.ManualApprovalID = ""
				}
				db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{queued}}}
				q := NewMergeQueue(db, host)
				if ran, err := q.RunNext(ctx, e.ProjectID); !ran || err != nil {
					t.Fatalf("queue run (manual=%v): %v, %v", manual, ran, err)
				}
				if got := db.v.Entries[0]; got.State != MergeBlocked || got.BlockedCode != "review_required" ||
					got.ExpectedTargetOID != "" || got.CandidateTreeOID != "" || len(db.notes) != 1 || db.notes[0].Reason != "needs_review" ||
					host.preflight != 0 || host.writes != 0 || host.apply != 0 {
					t.Fatalf("invalid target reached delivery (manual=%v): %+v, notices=%+v", manual, got, db.notes)
				}
				if manual {
					version := db.v.Version
					if err := q.RequestManualDelivery(ctx, e.ProjectID, e.TaskID, e.Revision, version, e.ManualApprovalID); !errors.Is(err, botchat.ErrDenied) || db.v.Version != version {
						t.Fatalf("owner approval requeued an invalid target: %v", err)
					}
				}
			}

			e.State, e.ReviewSeq, e.PolicyVersion = MergeApplying, 1, 1
			p := PreparedDelivery{TargetOID: e.ManualApprovalTargetOID, ResultTreeOID: e.ManualApprovalTreeOID}
			review := DeliveryReview{Seq: e.ReviewSeq, PolicyVersion: e.PolicyVersion, HardGateOK: true, Verified: true,
				IndependentOK: true, Candidate: deliveryCandidatePin(e, p)}
			apply := func() error { t.Fatal("invalid target started write-back"); return nil }
			if err := host.WithApplyAuthority(ctx, e, p, review, apply); !errors.Is(err, botchat.ErrManualMergeNeedsReview) || host.writes != 0 {
				t.Fatalf("invalid target reached the approval writer: writes=%d, %v", host.writes, err)
			}
			f := newBotWorkFixture(t)
			if err := f.bridge.WithManualMergeAuthority(ctx, e, p, review, "journal-entry", apply); !errors.Is(err, botchat.ErrManualMergeNeedsReview) {
				t.Fatalf("manual authority accepted an invalid Git target: %v", err)
			}
			e.ManualApprovalID = ""
			if err := f.bridge.WithBotMergeAuthority(ctx, e, p, review, apply); !errors.Is(err, botchat.ErrDenied) {
				t.Fatalf("automatic authority accepted an invalid Git target: %v", err)
			}
		})
	}
}

func TestManualMergeStopsForSameTreeOnDifferentTargetOID(t *testing.T) {
	e, host := fakeManualDelivery()
	e.ManualApprovalTargetOID = strings.Repeat("d", 40)
	db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e}}}
	if ran, err := NewMergeQueue(db, host).RunNext(t.Context(), "proj"); !ran || err != nil {
		t.Fatalf("queue run = %v, %v", ran, err)
	}
	got := db.v.Entries[0]
	if got.State != MergeBlocked || got.CandidateTreeOID != "" || got.ExpectedTargetOID != "" || host.writes != 0 || host.apply != 0 ||
		len(db.notes) != 1 || db.notes[0].Reason != "ref_moved" {
		t.Fatalf("same tree did not stop on a changed target OID: %+v, notices=%+v", got, db.notes)
	}
}

func TestManualMergeFailedRecheckClearsFormerPreview(t *testing.T) {
	e, host := fakeManualDelivery()
	e.CandidateTreeOID = e.ManualApprovalTreeOID // Retained by the owner enqueue reducer.
	host.verified = false
	db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e}}}
	if ran, err := NewMergeQueue(db, host).RunNext(t.Context(), "proj"); !ran || err != nil {
		t.Fatalf("queue run = %v, %v", ran, err)
	}
	got := db.v.Entries[0]
	if got.State != MergeBlocked || got.CandidateTreeOID != "" || got.ExpectedTargetOID != "" || host.writes != 0 {
		t.Fatalf("unverified result retained old preview: %+v", got)
	}
}

func TestManualMergeApprovalMismatchMakesNoWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*DeliveryEntry, *fakeManualDeliveryHost)
	}{
		{"tree differs after queue read", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) {
			h.approval.fact.CandidateTreeOID = strings.Repeat("d", 40)
		}},
		{"already consumed by this entry", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.approval.fact.ConsumedBy = "journal-entry" }},
		{"project differs", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.approval.fact.ProjectID = "other" }},
		{"task differs", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.approval.fact.TaskID = "other" }},
		{"revision differs", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.approval.fact.Revision++ }},
		{"policy differs", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.approval.fact.PolicyRev++ }},
		{"review bound to old target", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.staleReview = true }},
		{"target differs", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.approval.fact.TargetRef = "refs/heads/other" }},
		{"ledger target OID differs", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) {
			h.approval.fact.TargetOID = strings.Repeat("d", 40)
		}},
		{"candidate differs", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) {
			h.approval.fact.CandidateOID = strings.Repeat("d", 40)
		}},
		{"not a user approval", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.approval.fact.Actor = botchat.Actor{} }},
		{"enqueue without approval", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.approval.fact.ID = "" }},
		{"hard rule", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.hard = false }},
		{"acceptance unverified", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.verified = false }},
		{"consume CAS fails", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.approval.consumeErr = store.ErrBotConflict }},
		{"consume commit fails", func(_ *DeliveryEntry, h *fakeManualDeliveryHost) { h.failCommit = true }},
		{"plain manifest differs", func(e *DeliveryEntry, h *fakeManualDeliveryHost) {
			e.TargetRef, e.BranchRef, e.CandidateOID, e.ManualApprovalTargetOID, e.ManualApprovalTreeOID = "", "", "", "", ""
			e.ManualApprovalManifestDigest = e.ManifestDigest
			h.approval.fact.TargetRef, h.approval.fact.TargetOID, h.approval.fact.CandidateOID, h.approval.fact.CandidateTreeOID = "", "", "", ""
			h.approval.fact.ManifestDigest = strings.Repeat("b", 64)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, host := fakeManualDelivery()
			tc.change(&e, host)
			db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e}}}
			if ran, _ := NewMergeQueue(db, host).RunNext(t.Context(), "proj"); !ran {
				t.Fatal("did not evaluate approval")
			}
			if host.apply != 0 || host.consumes != 0 || db.v.Entries[0].State != MergeBlocked || db.v.Entries[0].BranchRef != e.BranchRef {
				t.Fatalf("refusal wrote, spent approval, or lost candidate: %+v; applied=%d consumed=%d", db.v.Entries[0], host.apply, host.consumes)
			}
			if len(db.notes) != 1 || db.notes[0].Kind != "needs_user" || db.notes[0].Reason != "needs_review" {
				t.Fatalf("expected manual review todo: %+v", db.notes)
			}
			if (!host.hard || !host.verified) && host.writes != 0 {
				t.Fatal("hard and acceptance gates must stop before consumption")
			}
		})
	}
}

func TestManualMergeApprovalCommitsOnceAfterIndependentPass(t *testing.T) {
	e, host := fakeManualDelivery()
	first := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e}}}
	if ran, err := NewMergeQueue(first, host).RunNext(t.Context(), "proj"); !ran || err != nil || first.v.Entries[0].State != MergeApplied {
		t.Fatalf("owner approval and independent pass did not authorize writeback: %v, %v, %+v", ran, err, first.v.Entries[0])
	}
	second := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e}}}
	if ran, err := NewMergeQueue(second, host).RunNext(t.Context(), "proj"); !ran || err != nil || second.v.Entries[0].State != MergeBlocked {
		t.Fatalf("spent approval was not blocked: %v, %v, %+v", ran, err, second.v.Entries[0])
	}
	if host.apply != 1 || host.consumes != 1 || len(second.notes) != 1 || second.notes[0].Reason != "needs_review" {
		t.Fatalf("spent twice or missing todo: applies=%d consumes=%d, notes=%+v", host.apply, host.consumes, second.notes)
	}
}

func TestManualMergeApprovalStaysSpentAfterUncertainWriteBack(t *testing.T) {
	e, host := fakeManualDelivery()
	host.applyErr = ErrDeliveryUncertain
	db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e}}}
	if _, err := NewMergeQueue(db, host).RunNext(t.Context(), "proj"); !errors.Is(err, ErrDeliveryUncertain) {
		t.Fatalf("expected uncertain write-back: %v", err)
	}
	q := NewMergeQueue(db, host)
	if err := q.RecoverProject(t.Context(), "proj"); err != nil {
		t.Fatal(err)
	}
	if ran, err := q.RunNext(t.Context(), "proj"); ran || err != nil || host.apply != 1 || host.consumes != 1 ||
		host.approval.fact.ConsumedBy == "" || db.v.Entries[0].State != MergeUncertain {
		t.Fatalf("uncertain apply lost or reused approval: ran=%v err=%v applies=%d consumed=%d entry=%+v", ran, err, host.apply, host.consumes, db.v.Entries[0])
	}
}

func TestMergeQueueStopsForTreeMismatchAndManualApprovalNeverWaivesReview(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tree     string
		hard     bool
		applyErr error
		wantRuns int
	}{
		{"missing tree binding", "", true, nil, 0},
		{"stale approval", strings.Repeat("d", 40), true, nil, 0},
		{"hard gate refused", strings.Repeat("c", 40), false, nil, 0},
		{"actual tree mismatch", strings.Repeat("c", 40), true, ErrDeliveryTreeMismatch, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := fakeDeliveryEntry("a", 1)
			e.BranchRef = "refs/heads/sous/kept-a"
			e.ManualApprovalID, e.ManualApprovalTargetOID, e.ManualApprovalTreeOID = "owner-approval", strings.Repeat("a", 40), tc.tree
			db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{e}}}
			host := &fakeDeliveryHost{authorization: true, hard: tc.hard, verified: true, independent: true, applyErr: tc.applyErr}
			q := NewMergeQueue(db, host)
			if ran, err := q.RunNext(t.Context(), "proj"); !ran || err != nil {
				t.Fatalf("queue run: %v, %v", ran, err)
			}
			if host.apply != tc.wantRuns || host.applied || db.v.Entries[0].State != MergeBlocked || db.v.Entries[0].BranchRef != e.BranchRef {
				t.Fatalf("stale review wrote or lost the candidate: %+v", db.v.Entries[0])
			}
			if len(db.notes) != 1 || db.notes[0].Code != "review_required" || db.notes[0].Reason != "needs_review" || !slices.Equal(db.notes[0].Paths, []string{"a.txt"}) {
				t.Fatalf("review todo: %+v", db.notes)
			}
			if tc.wantRuns == 1 && (len(db.evidence) != 1 || db.evidence[0].Outcome != "unchanged") {
				t.Fatalf("pre-write mismatch did not record an unchanged outcome: %+v", db.evidence)
			}
		})
	}
}

func TestMergeQueueBlocksMovedTargetUntilRequeuedAndRecoversMissedACK(t *testing.T) {
	db := &fakeDeliveryQueue{v: DeliveryQueueView{Version: 1, Entries: []DeliveryEntry{fakeDeliveryEntry("a", 1)}}, failFinish: true}
	host := &fakeDeliveryHost{authorization: true, hard: true, verified: true, independent: true, moveOnce: true}
	q := NewMergeQueue(db, host)
	if _, err := q.RunNext(t.Context(), "proj"); err != nil {
		t.Fatal(err)
	}
	if db.v.Entries[0].State != MergeBlocked || host.applied || len(db.evidence) != 1 || db.evidence[0].Outcome != "unchanged" {
		t.Fatal("target movement did not stop before writing")
	}
	if len(db.notes) != 1 || db.notes[0].Code != "target_moved" || db.notes[0].Reason != "ref_moved" || !slices.Equal(db.notes[0].Paths, []string{"a.txt"}) {
		t.Fatalf("target movement todo: %+v", db.notes)
	}
	if ran, err := q.RunNext(t.Context(), "proj"); ran || err != nil || host.reviews != 1 {
		t.Fatalf("target movement automatically retried: %v, %v", ran, err)
	}
	if err := q.RequestManualDelivery(t.Context(), "proj", "a", 1, db.v.Version, "forged"); !errors.Is(err, botchat.ErrDenied) {
		t.Fatalf("queue accepted an unrecorded user decision: %v", err)
	}
	// The authenticated owner selected the new review and its exact tree.
	db.v.Entries[0].ManualApprovalID, db.v.Entries[0].ManualApprovalTargetOID, db.v.Entries[0].ManualApprovalTreeOID = "owner-decision", strings.Repeat("a", 40), strings.Repeat("c", 40)
	if err := q.RequestManualDelivery(t.Context(), "proj", "a", 1, db.v.Version, "owner-decision"); err != nil {
		t.Fatal(err)
	}
	if d := db.v.Entries[0]; d.State != MergeQueued || d.ReviewSeq != 0 || d.CandidateTreeOID != "" {
		t.Fatal("manual requeue reused the old review")
	}
	if _, err := q.RunNext(t.Context(), "proj"); err == nil {
		t.Fatal("expected lost acknowledgement")
	}
	if db.v.Entries[0].State != MergeApplying || !host.applied || host.apply != 2 || host.reviews != 2 || len(db.notes) != 1 || len(db.evidence) != 1 {
		t.Fatal("expected a successful manual write with a missing acknowledgement")
	}
	db.failFinish = false
	q = NewMergeQueue(db, host) // new process's queue object
	if err := q.RecoverProject(t.Context(), "proj"); err != nil {
		t.Fatal(err)
	}
	if host.apply != 2 || db.v.Entries[0].State != MergeApplied || len(db.evidence) != 2 || db.evidence[1].Outcome != "applied" ||
		len(db.notes) != 2 || db.notes[0].Reason != "ref_moved" || db.notes[1].Kind != "merged" {
		t.Fatalf("recovery must add one acknowledgement and one merge notice without writing again: applies=%d evidence=%+v notices=%+v", host.apply, db.evidence, db.notes)
	}
	version := db.v.Version
	if err := q.RecoverProject(t.Context(), "proj"); err != nil {
		t.Fatal(err)
	}
	if host.apply != 2 || db.v.Version != version || len(db.evidence) != 2 || len(db.notes) != 2 {
		t.Fatalf("second recovery was not a no-op: applies=%d version=%d evidence=%+v notices=%+v", host.apply, db.v.Version, db.evidence, db.notes)
	}
}
