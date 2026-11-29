package hub

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

type fakeRework struct {
	reserved, badPrep, badSession, staleDrain, lost bool
	deny                                            agentReworkStage
	prepares, loads, sends, records                 int
}

func (f *fakeRework) Check(_ context.Context, _ agentReworkClaim, s agentReworkStage) error {
	if s == f.deny {
		return botchat.ErrDenied
	}
	return nil
}
func (f *fakeRework) PromptState(_ context.Context, _ agentReworkClaim, key string) (agentReworkPromptState, error) {
	if key != "rework:12" {
		return 0, errors.New("bad key")
	}
	if f.records != 0 {
		return reworkPromptDrained, nil
	}
	if f.reserved {
		return reworkPromptReserved, nil
	}
	return reworkPromptAbsent, nil
}
func (f *fakeRework) ReservePrompt(ctx context.Context, c agentReworkClaim, _ agentReworkLoadProof) (bool, error) {
	state, err := f.PromptState(ctx, c, "rework:12")
	if state != reworkPromptAbsent || err != nil {
		return false, err
	}
	f.reserved = true
	return true, nil
}
func (f *fakeRework) RecordDrain(_ context.Context, _ agentReworkClaim, _ agentReworkDrain) error {
	f.records++
	return nil
}
func (f *fakeRework) Prepare(_ context.Context, c agentReworkClaim) (agentReworkPreparation, error) {
	f.prepares++
	p := agentReworkPreparation{IntentSeq: c.IntentSeq, NextRev: c.NextRev, Epoch: c.Epoch, Seq: 40, CopyID: c.Pin.CopyID, LeaseID: c.LeaseID,
		DirectoryIdentity: c.DirectoryIdentity, DirectoryEpoch: c.DirectoryEpoch, ScopeDigest: c.ScopeDigest, BaseOID: c.Pin.TargetOID, BaseManifest: "new-base", RetainedOID: c.Pin.CandidateOID, RetainedManifest: c.Pin.ManifestDigest}
	if f.badPrep {
		p.Seq = 0
	}
	return p, nil
}
func (f *fakeRework) Load(_ context.Context, c agentReworkClaim, prep agentReworkPreparation) (agentReworkSession, error) {
	f.loads++
	return fakeReworkSession{f, c, prep}, nil
}

type fakeReworkSession struct {
	f    *fakeRework
	c    agentReworkClaim
	prep agentReworkPreparation
}

func (s fakeReworkSession) LoadProof() agentReworkLoadProof {
	id := s.c.SessionID
	if s.f.badSession {
		id = "other"
	}
	return agentReworkLoadProof{Preparation: s.prep, Ready: guestwork.ReadySession{SessionID: id, Loaded: true}, BaseManifestDigest: s.prep.BaseManifest, EvidenceID: "load-proof"}
}
func (s fakeReworkSession) Close() error { return nil }
func (s fakeReworkSession) Prompt(_ context.Context, key, text string) (agentReworkDrain, error) {
	s.f.sends++
	if !s.f.reserved || key != "rework:12" || text != "fix this candidate" || s.f.lost {
		return agentReworkDrain{}, errors.New("no disposition")
	}
	c := s.c
	d := agentReworkDrain{IntentSeq: c.IntentSeq, Epoch: c.Epoch, Incarnation: c.Incarnation, DrainSeq: 43, AgentID: c.AgentID, SessionID: c.SessionID, LeaseID: c.LeaseID}
	if s.f.staleDrain {
		d.Epoch = c.PreviousEpoch
	}
	return d, nil
}

func TestAgentReworkExecutionFences(t *testing.T) {
	combo := autowork.ReworkCombination{HostRunner: "host", GuestRunner: "guest", Helper: "helper", Adapter: "adapter", CLI: "cli", Source: "source", Binding: "binding"}
	c := agentReworkClaim{IntentSeq: 12, NextRev: 2, PreviousEpoch: 7, Epoch: 8, Incarnation: 3, AgentID: "agent", SessionID: "original-acp", LeaseID: "new-lease",
		DirectoryIdentity: "dir", DirectoryEpoch: "dir-epoch", ScopeDigest: "scope", Instruction: "fix this candidate", Deadline: time.Now().Add(time.Minute), Combination: combo,
		Pin: autowork.ReworkSourcePin{TaskID: "task", ProjectID: "project", CopyID: "copy", Revision: 1, TargetOID: "base", CandidateOID: "old", ManifestDigest: "manifest"}}
	for _, tt := range []struct {
		name      string
		f         fakeRework
		qualified bool
		want      error
		counts    [4]int
	}{
		{"unqualified", fakeRework{}, false, botchat.ErrDenied, [4]int{}},
		{"prepared", fakeRework{}, true, nil, [4]int{1, 1, 1, 1}},
		{"no prepare proof", fakeRework{badPrep: true}, true, botchat.ErrStaleVersion, [4]int{1, 0, 0, 0}},
		{"wrong session", fakeRework{badSession: true}, true, botchat.ErrStaleVersion, [4]int{1, 1, 0, 0}},
		{"revoked before load", fakeRework{deny: reworkLoad}, true, botchat.ErrDenied, [4]int{1, 0, 0, 0}},
		{"revoked before reservation", fakeRework{deny: reworkSend}, true, botchat.ErrDenied, [4]int{1, 1, 0, 0}},
		{"revoked after reservation", fakeRework{deny: reworkDispatch}, true, errReworkPromptUnknown, [4]int{1, 1, 0, 0}},
		{"revoked before collect", fakeRework{deny: reworkCollect}, true, botchat.ErrDenied, [4]int{1, 1, 1, 0}},
		{"old result", fakeRework{staleDrain: true}, true, errReworkPromptUnknown, [4]int{1, 1, 1, 0}},
		{"lost result", fakeRework{lost: true}, true, errReworkPromptUnknown, [4]int{1, 1, 1, 0}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &tt.f
			qualified := func(got autowork.ReworkCombination) bool { return tt.qualified && got == combo }
			if err := runAgentRework(t.Context(), c, f, f, qualified); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			counts := func() [4]int { return [4]int{f.prepares, f.loads, f.sends, f.records} }
			if got := counts(); got != tt.counts {
				t.Fatalf("calls %v, want %v", got, tt.counts)
			}
			if f.reserved {
				want := errReworkPromptUnknown
				if f.records > 0 {
					want = nil
				}
				if err := runAgentRework(t.Context(), c, f, f, qualified); !errors.Is(err, want) || counts() != tt.counts {
					t.Fatalf("reserved prompt recreated external work: %v %v", err, counts())
				}
			}
		})
	}
}
