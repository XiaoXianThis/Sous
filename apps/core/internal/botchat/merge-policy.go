package botchat

import (
	"errors"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// ErrManualMergeNeedsReview leaves the candidate pending without authorizing a write.
var ErrManualMergeNeedsReview = errors.New("needs_review")

// MergeCandidatePin identifies the exact input to the host's review and
// write-back. Plain directories have a manifest and no Git fields.
type MergeCandidatePin struct {
	ProjectID, TaskID                                    string
	Revision                                             int64
	TargetRef, TargetOID, CandidateOID, CandidateTreeOID string
	ManifestDigest                                       string
}

func (p MergeCandidatePin) valid() bool {
	if !validID(p.ProjectID) || p.ProjectID == "misc" || !validID(p.TaskID) || p.Revision <= 0 || !validID(p.ManifestDigest) {
		return false
	}
	if p.TargetRef == "" {
		return p.TargetOID == "" && p.CandidateOID == "" && p.CandidateTreeOID == ""
	}
	branch, ok := strings.CutPrefix(p.TargetRef, "refs/heads/")
	return ok && branch != "" && validID(p.TargetRef) && validID(p.TargetOID) && validID(p.CandidateOID) && validID(p.CandidateTreeOID)
}

type MergeDelegationPin struct {
	ID       string
	Revision int64
}

// MergeAuthorityPin is recorded from resolved facts when the reviewed
// candidate is bound. It is not itself an authorization.
type MergeAuthorityPin struct {
	BotID, ProjectID, GrantID                   string
	GrantSourceSeq, PermVersion, DirectoryEpoch int64
	Generation                                  int64
	Chain                                       [2]MergeDelegationPin
}

// PinMergeAuthority captures the revisions the final automatic gate must
// still see. Capture from the writer's resolved facts, not tool arguments.
func PinMergeAuthority(a Authorization) (MergeAuthorityPin, error) {
	if a.Stage != StageMerge || a.Operation != OpAutoMerge || len(a.Chain) == 0 || len(a.Chain) > 2 {
		return MergeAuthorityPin{}, ErrDenied
	}
	p := MergeAuthorityPin{BotID: a.Perms.BotID, ProjectID: a.ProjectID, GrantID: a.Grant.ID, GrantSourceSeq: a.Grant.SourceSeq,
		PermVersion: a.Perms.Version, DirectoryEpoch: a.Directory.Epoch, Generation: a.Rules.Generation}
	for i, d := range a.Chain {
		p.Chain[i] = MergeDelegationPin{ID: d.ID, Revision: d.Revision}
	}
	return p, nil
}

type MergeReview struct {
	Candidate                           MergeCandidatePin
	Seq, PolicyVersion                  int64
	HardGateOK, Verified, IndependentOK bool
	RequireIndependent                  bool // Set for conflict repairs, new rework revisions and review retries.
}

// ManualMergeApproval is the policy view of A's persisted approval. Actor
// comes from the recorded user event, not a merge request or enqueue intent.
type ManualMergeApproval struct {
	ID, ProjectID, TaskID                                string
	Revision, PolicyRev, At                              int64
	TargetRef, TargetOID, CandidateOID, CandidateTreeOID string
	ManifestDigest, ConsumedBy                           string
	Actor                                                Actor
}

// ReadManualMergeApproval uses the active writer. The storage lookup only
// returns approvals whose original event was written by the user.
func ReadManualMergeApproval(w *store.Writer, id string) (ManualMergeApproval, error) {
	if w == nil {
		return ManualMergeApproval{}, ErrUnsupportedPhase
	}
	a, err := w.ManualMergeApproval(id)
	if err != nil {
		return ManualMergeApproval{}, err
	}
	return ManualMergeApproval{
		ID: a.ID, ProjectID: a.ProjectID, TaskID: a.TaskID, Revision: a.Revision, PolicyRev: a.PolicyRev, At: a.At,
		TargetRef: a.TargetRef, TargetOID: a.TargetOID, CandidateOID: a.CandidateOID, CandidateTreeOID: a.CandidateTreeOID,
		ManifestDigest: a.ManifestDigest, ConsumedBy: a.ConsumedBy, Actor: Actor{Kind: ActorUser, ID: "user"},
	}, nil
}

// MergeAuthorization checks facts from the final write-back boundary. B binds
// LookupManualApproval to the same writer that must consume the approval before
// applying the candidate. The lookup must return only persisted approvals.
type MergeAuthorization struct {
	Candidate            MergeCandidatePin
	Review               MergeReview
	Automatic            *Authorization
	ReviewedAuthority    MergeAuthorityPin
	ManualApprovalID     string
	LookupManualApproval func(id string) (ManualMergeApproval, error)
}

func AuthorizeMerge(a MergeAuthorization) error {
	reviewed := a.Candidate.valid() && a.Review.Seq > 0 && a.Review.HardGateOK && a.Review.Verified
	if a.ManualApprovalID != "" || a.LookupManualApproval != nil {
		// User approval cannot replace the required semantic review of a repair,
		// the hard gate, or verification of the exact candidate being written back.
		if !reviewed || a.Candidate != a.Review.Candidate || a.Review.RequireIndependent && !a.Review.IndependentOK {
			return ErrManualMergeNeedsReview
		}
		return authorizeManualMerge(a)
	}
	if !reviewed || !a.Review.IndependentOK {
		return ErrDenied
	}
	if a.Candidate != a.Review.Candidate {
		return ErrStaleVersion
	}
	if a.Automatic == nil || a.Automatic.ProjectID != a.Candidate.ProjectID {
		return ErrDenied
	}
	live := *a.Automatic
	pin, err := PinMergeAuthority(live)
	if err != nil {
		return err
	}
	if pin != a.ReviewedAuthority || a.Review.PolicyVersion <= 0 || a.Review.PolicyVersion != live.Perms.Version {
		return ErrStaleVersion
	}
	return Authorize(live)
}

func authorizeManualMerge(a MergeAuthorization) error {
	if a.Automatic != nil || !validID(a.ManualApprovalID) || a.LookupManualApproval == nil || a.Review.PolicyVersion <= 0 {
		return ErrManualMergeNeedsReview
	}
	m, err := a.LookupManualApproval(a.ManualApprovalID)
	if errors.Is(err, store.ErrNotFound) {
		return ErrManualMergeNeedsReview
	}
	if err != nil {
		return err
	}
	p := a.Candidate
	if m.ID != a.ManualApprovalID || m.Actor != (Actor{Kind: ActorUser, ID: "user"}) || m.ConsumedBy != "" ||
		m.ProjectID != p.ProjectID || m.TaskID != p.TaskID || m.Revision != p.Revision || m.PolicyRev != a.Review.PolicyVersion ||
		m.TargetRef != p.TargetRef || m.TargetOID != p.TargetOID || m.CandidateOID != p.CandidateOID || m.CandidateTreeOID != p.CandidateTreeOID {
		return ErrManualMergeNeedsReview
	}
	if p.TargetRef == "" && m.ManifestDigest != p.ManifestDigest || p.TargetRef != "" && m.ManifestDigest != "" {
		return ErrManualMergeNeedsReview
	}
	return nil
}
