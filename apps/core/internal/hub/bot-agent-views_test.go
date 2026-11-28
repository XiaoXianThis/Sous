package hub

import (
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestAgentMergeSelectionRequiresPreparedApproval(t *testing.T) {
	base := agentMergeSnapshot{liveDirAndBot: true, workDone: true, policy: 3, reason: "needs_review", verdict: store.MergeReviewVerdict{Passed: true},
		candidate: store.MergeCandidate{State: autowork.MergeBlocked, BlockedCode: "review_required",
			Revision: 1, ReadySeq: 4, ReviewSeq: 5, PolicyVersion: 3, ManifestDigest: "manifest"}}
	if approval := base.selection(); approval == nil || approval.ManifestDigest != "manifest" {
		t.Fatalf("verified plain candidate is not approvable: %+v", approval)
	}
	noReview := base
	noReview.verdict = store.MergeReviewVerdict{Rejected: true}
	if noReview.selection() != nil {
		t.Fatal("plain approval offered without review evidence")
	}
	revoked := base
	revoked.candidate.BlockedCode = "authorization_changed"
	if revoked.selection() != nil {
		t.Fatal("a needs_review todo cannot turn changed authority into a plain approval")
	}

	git := base
	git.candidate.TargetRef, git.candidate.ExpectedTargetOID = "refs/heads/main", "target"
	git.candidate.CandidateOID, git.candidate.CandidateTreeOID = "candidate", "reviewed-tree"
	if approval := git.selection(); approval == nil || approval.TargetOID != "target" || approval.CandidateTreeOID != "reviewed-tree" {
		t.Fatalf("Git approval did not pin both the target and reviewed tree: %+v", approval)
	}
	for _, ref := range []string{"refs/heads/main", localrun.AgentCopyDetachedTarget} {
		moved := git
		moved.candidate.TargetRef = ref
		if ref == "refs/heads/main" {
			moved.candidate.ExpectedTargetOID = ""
		}
		if moved.selection() != nil {
			t.Fatalf("approval offered without a writable, pinned Git target: %s", ref)
		}
	}
}
