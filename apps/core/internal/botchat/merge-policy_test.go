package botchat

import (
	"errors"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func mergeAuthorization() MergeAuthorization {
	p := MergeCandidatePin{ProjectID: web.ID, TaskID: "task", Revision: 2, TargetRef: "refs/heads/main", TargetOID: "target",
		CandidateOID: "candidate", CandidateTreeOID: "reviewed-tree", ManifestDigest: "manifest"}
	return MergeAuthorization{Candidate: p, Review: MergeReview{Candidate: p, Seq: 11, HardGateOK: true, Verified: true, IndependentOK: true}}
}

func TestAuthorizeMergeRequiresNamedGitTarget(t *testing.T) {
	for _, tt := range []struct {
		name, ref string
		valid     bool
	}{
		{"local branch", "refs/heads/main", true},
		{"HEAD", "HEAD", false},
		{"empty", "", false},
		{"empty branch name", "refs/heads/", false},
		{"unqualified branch", "main", false},
		{"tag", "refs/tags/main", false},
		{"remote tracking ref", "refs/remotes/origin/main", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := mergeAuthorization()
			a.Candidate.TargetRef = tt.ref
			a.Review.Candidate = a.Candidate

			live := authorization()
			live.Chain = []Delegation{delegationOf(live, "helper-delegation", "message", "")}
			live.Stage, live.Operation, live.NewScope, live.Deadline = StageMerge, OpAutoMerge, nil, time.Time{}
			auto := a
			auto.Review.PolicyVersion, auto.Automatic = live.Perms.Version, &live
			var err error
			auto.ReviewedAuthority, err = PinMergeAuthority(live)
			if err != nil {
				t.Fatal(err)
			}

			manual := a
			manual.Review.IndependentOK, manual.Review.PolicyVersion = false, 4
			manual.ManualApprovalID = "approval"
			p := a.Candidate
			m := ManualMergeApproval{ID: manual.ManualApprovalID, Actor: owner, ProjectID: p.ProjectID, TaskID: p.TaskID, Revision: p.Revision,
				TargetRef: p.TargetRef, TargetOID: p.TargetOID, CandidateOID: p.CandidateOID, CandidateTreeOID: p.CandidateTreeOID, PolicyRev: manual.Review.PolicyVersion}
			if p.TargetRef == "" {
				m.ManifestDigest = p.ManifestDigest
			}
			manual.LookupManualApproval = func(string) (ManualMergeApproval, error) { return m, nil }

			var wantAuto, wantManual error
			if !tt.valid {
				wantAuto, wantManual = ErrDenied, ErrManualMergeNeedsReview
			}
			if err := AuthorizeMerge(auto); !errors.Is(err, wantAuto) {
				t.Errorf("automatic: %v, want %v", err, wantAuto)
			}
			if err := AuthorizeMerge(manual); !errors.Is(err, wantManual) {
				t.Errorf("manual: %v, want %v", err, wantManual)
			}
		})
	}
}

func TestAuthorizeAutomaticMergeChecksLiveAuthorityAndReview(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*MergeAuthorization)
		want   error
	}{
		{"bound automatic review", func(*MergeAuthorization) {}, nil},
		{"global disabled", func(a *MergeAuthorization) { a.Automatic.Rules.GlobalMerge = false }, ErrDenied},
		{"bot disabled", func(a *MergeAuthorization) { a.Automatic.Perms.AutoMerge = false }, ErrDenied},
		{"bot role lost operation", func(a *MergeAuthorization) { a.Automatic.Perms.Operations = []Operation{OpExecute} }, ErrDenied},
		{"root revoked", func(a *MergeAuthorization) { a.Automatic.Grant.Revoked = true }, ErrDenied},
		{"delegation stopped", func(a *MergeAuthorization) { a.Automatic.Chain[0].State = DelegationStopped }, ErrDenied},
		{"delegation changed after review", func(a *MergeAuthorization) { a.Automatic.Chain[0].Revision++ }, ErrStaleVersion},
		{"policy changed after review", func(a *MergeAuthorization) {
			a.Automatic.Perms.Version++
			a.Automatic.Turn.PermVersion++
		}, ErrStaleVersion},
		{"review names wrong policy", func(a *MergeAuthorization) { a.Review.PolicyVersion++ }, ErrStaleVersion},
		{"target changed after review", func(a *MergeAuthorization) { a.Candidate.TargetOID = "moved" }, ErrStaleVersion},
		{"tree changed after review", func(a *MergeAuthorization) { a.Candidate.CandidateTreeOID = "new-tree" }, ErrStaleVersion},
		{"review failed", func(a *MergeAuthorization) { a.Review.IndependentOK = false }, ErrDenied},
		{"wrong stage", func(a *MergeAuthorization) { a.Automatic.Stage = StageDelivery }, ErrDenied},
	} {
		t.Run(tt.name, func(t *testing.T) {
			live := authorization()
			live.Chain = []Delegation{delegationOf(live, "helper-delegation", "message", "")}
			live.Stage, live.Operation, live.NewScope, live.Deadline = StageMerge, OpAutoMerge, nil, time.Time{}
			a := mergeAuthorization()
			a.Review.PolicyVersion, a.Automatic = live.Perms.Version, &live
			var err error
			a.ReviewedAuthority, err = PinMergeAuthority(live)
			if err != nil {
				t.Fatal(err)
			}
			tt.mutate(&a)
			if err := AuthorizeMerge(a); !errors.Is(err, tt.want) {
				t.Fatalf("AuthorizeMerge: %v, want %v", err, tt.want)
			}
		})
	}
}

func TestAuthorizeManualMergeRequiresExactOwnerApprovalAndReview(t *testing.T) {
	plainDirectory := func(a *MergeAuthorization, m *ManualMergeApproval) {
		a.Candidate.TargetRef, a.Candidate.TargetOID, a.Candidate.CandidateOID, a.Candidate.CandidateTreeOID = "", "", "", ""
		a.Review.Candidate = a.Candidate
		m.TargetRef, m.TargetOID, m.CandidateOID, m.CandidateTreeOID, m.ManifestDigest = "", "", "", "", a.Candidate.ManifestDigest
	}
	readFailure := errors.New("approval reader failed")
	for _, tt := range []struct {
		name   string
		mutate func(*MergeAuthorization, *ManualMergeApproval)
		want   error
	}{
		{"owner approval replaces independent review", func(*MergeAuthorization, *ManualMergeApproval) {}, nil},
		{"no approval id", func(a *MergeAuthorization, _ *ManualMergeApproval) { a.ManualApprovalID = "" }, ErrManualMergeNeedsReview},
		{"no approval reader", func(a *MergeAuthorization, _ *ManualMergeApproval) { a.LookupManualApproval = nil }, ErrManualMergeNeedsReview},
		{"enqueue id is not approval", func(a *MergeAuthorization, _ *ManualMergeApproval) {
			a.ManualApprovalID = "enqueue-intent"
		}, ErrManualMergeNeedsReview},
		{"read error does not authorize", func(a *MergeAuthorization, _ *ManualMergeApproval) {
			a.LookupManualApproval = func(string) (ManualMergeApproval, error) { return ManualMergeApproval{}, readFailure }
		}, readFailure},
		{"not a user event", func(_ *MergeAuthorization, m *ManualMergeApproval) { m.Actor = Actor{Kind: ActorBot, ID: "user"} }, ErrManualMergeNeedsReview},
		{"already consumed", func(_ *MergeAuthorization, m *ManualMergeApproval) { m.ConsumedBy = "entry" }, ErrManualMergeNeedsReview},
		{"wrong approval id", func(_ *MergeAuthorization, m *ManualMergeApproval) { m.ID = "other" }, ErrManualMergeNeedsReview},
		{"wrong candidate tree", func(_ *MergeAuthorization, m *ManualMergeApproval) { m.CandidateTreeOID = "other" }, ErrManualMergeNeedsReview},
		{"Git approval with a plain directory digest", func(_ *MergeAuthorization, m *ManualMergeApproval) { m.ManifestDigest = "manifest" }, ErrManualMergeNeedsReview},
		{"same tree different candidate", func(_ *MergeAuthorization, m *ManualMergeApproval) { m.CandidateOID = "other" }, ErrManualMergeNeedsReview},
		{"same tree different project", func(_ *MergeAuthorization, m *ManualMergeApproval) { m.ProjectID = "other" }, ErrManualMergeNeedsReview},
		{"same tree different task", func(_ *MergeAuthorization, m *ManualMergeApproval) { m.TaskID = "other" }, ErrManualMergeNeedsReview},
		{"wrong candidate revision", func(_ *MergeAuthorization, m *ManualMergeApproval) { m.Revision++ }, ErrManualMergeNeedsReview},
		{"wrong target ref", func(_ *MergeAuthorization, m *ManualMergeApproval) { m.TargetRef = "refs/heads/other" }, ErrManualMergeNeedsReview},
		{"policy drift", func(a *MergeAuthorization, _ *ManualMergeApproval) { a.Review.PolicyVersion++ }, ErrManualMergeNeedsReview},
		{"target moved after review", func(a *MergeAuthorization, _ *ManualMergeApproval) { a.Candidate.TargetOID = "moved" }, ErrManualMergeNeedsReview},
		{"empty target commit leaves the prepared tree unchanged", func(a *MergeAuthorization, _ *ManualMergeApproval) {
			a.Candidate.TargetOID = "target-with-empty-commit"
			a.Review.Candidate = a.Candidate
		}, ErrManualMergeNeedsReview},
		{"Git approval missing target tip", func(_ *MergeAuthorization, m *ManualMergeApproval) { m.TargetOID = "" }, ErrManualMergeNeedsReview},
		{"0037 hard gate blocked", func(a *MergeAuthorization, _ *ManualMergeApproval) { a.Review.HardGateOK = false }, ErrManualMergeNeedsReview},
		{"verification missing", func(a *MergeAuthorization, _ *ManualMergeApproval) { a.Review.Verified = false }, ErrManualMergeNeedsReview},
		{"no fallback to auto", func(a *MergeAuthorization, _ *ManualMergeApproval) { a.Automatic = &Authorization{} }, ErrManualMergeNeedsReview},
		{"plain directory approval", plainDirectory, nil},
		{"plain directory approval with target tip", func(a *MergeAuthorization, m *ManualMergeApproval) {
			plainDirectory(a, m)
			m.TargetOID = "target"
		}, ErrManualMergeNeedsReview},
		{"plain directory wrong manifest", func(a *MergeAuthorization, m *ManualMergeApproval) {
			plainDirectory(a, m)
			m.ManifestDigest = "another-manifest"
		}, ErrManualMergeNeedsReview},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := mergeAuthorization()
			a.Review.IndependentOK, a.Review.PolicyVersion = false, 4
			a.ManualApprovalID = "approval"
			p := a.Candidate
			m := ManualMergeApproval{ID: "approval", Actor: owner, ProjectID: p.ProjectID, TaskID: p.TaskID, Revision: p.Revision,
				TargetRef: p.TargetRef, TargetOID: p.TargetOID, CandidateOID: p.CandidateOID, CandidateTreeOID: p.CandidateTreeOID, PolicyRev: a.Review.PolicyVersion}
			a.LookupManualApproval = func(id string) (ManualMergeApproval, error) {
				if id != "approval" {
					return ManualMergeApproval{}, store.ErrNotFound
				}
				return m, nil
			}
			tt.mutate(&a, &m)
			if err := AuthorizeMerge(a); !errors.Is(err, tt.want) {
				t.Fatalf("AuthorizeMerge: %v, want %v", err, tt.want)
			}
		})
	}
}
