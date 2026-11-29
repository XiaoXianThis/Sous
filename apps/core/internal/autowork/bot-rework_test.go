package autowork

import (
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

func TestReworkAdmission(t *testing.T) {
	now := time.Now()
	pin := ReworkSourcePin{TaskID: "task", ProjectID: "p", CopyID: "copy", BranchRef: "refs/heads/sous/task", TargetRef: "refs/heads/main", CandidateOID: strings.Repeat("a", 40), TargetOID: strings.Repeat("b", 40), ManifestDigest: strings.Repeat("c", 64), Revision: 1, Version: 9, CheckpointSeq: 6}
	combo := ReworkCombination{"host", "guest", "helper", "adapter", "cli", "source", "binding"}
	scope := func(path string) botchat.Scope {
		return botchat.Scope{Objects: []botchat.ObjectRef{{Type: botchat.ObjectProject, ID: "p"}}, Operations: []botchat.Operation{botchat.OpExecute}, Paths: []string{path}}
	}
	newFacts := func() ReworkAdmissionFacts {
		return ReworkAdmissionFacts{
			Turn:        tool.BotTurn{Policy: botchat.Turn{BotID: "lead", ProjectID: "p", Generation: 10, PermVersion: 2}, ConversationID: "chat", TurnNo: 4},
			CurrentLead: store.Bot{ID: "lead", ProjectID: "p", Kind: string(botchat.RoleLead), PermVersion: 2},
			Candidate:   store.MergeCandidate{TaskID: pin.TaskID, ProjectID: pin.ProjectID, CopyID: pin.CopyID, Revision: pin.Revision, Version: pin.Version, BranchRef: pin.BranchRef, TargetRef: pin.TargetRef, CandidateOID: pin.CandidateOID, SourceBaseOID: strings.Repeat("d", 40), SourceTreeOID: strings.Repeat("e", 40), ManifestDigest: pin.ManifestDigest, SourceCheckpointSeq: pin.CheckpointSeq, RuntimeEpoch: 3, ReviewSeq: 8, State: MergeBlocked},
			Copy:        store.CopyLease{ID: "copy", TaskID: "task", ProjectID: "p", AgentID: "a", State: "retained", Mode: store.CopyIsolatedRW, PhysicalKey: "dir", DirectoryEpoch: "dir-epoch", RuntimeEpoch: 3, CandidateRev: 1, CheckpointSeq: 6},
			Agent:       store.AgentRef{ID: "a", TaskID: "task", ProjectID: "p", BotID: "lead", DelegationID: "d", CopyID: "copy", State: "ended", HelperID: "helper", AdapterVersion: "adapter", ACPSessionID: "session", RuntimeEpoch: 3, SessionIncarnation: 1},
			Pin:         pin, Instruction: ReworkInstruction{SourceSeq: 8, Kind: "review_changes", Pin: pin, Text: "Fix error handling"}, Combination: combo, JobKind: "dev", JobState: StateDone, DelegationID: "d", Deadline: now.Add(time.Minute), OriginalScope: scope("src"), RequestedScope: scope("src"), DrainSeq: 4, ReleaseSeq: 5, OpenTodo: true, AssetsVerified: true,
		}
	}
	qualified := func(c ReworkCombination) bool { return c == combo }
	if err := CheckReworkAdmission(now, pin, newFacts(), qualified); err != nil {
		t.Fatal(err)
	}
	f := newFacts()
	f.Instruction.Kind = "owner_instruction"
	if err := CheckReworkAdmission(now, pin, f, qualified); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*ReworkAdmissionFacts){
		"review stays read-only": func(f *ReworkAdmissionFacts) { f.JobKind = "review" },
		"forged author":          func(f *ReworkAdmissionFacts) { f.Turn.Policy.BotID = "agent:a" },
		"peer forward":           func(f *ReworkAdmissionFacts) { f.Instruction.Kind = "peer_data" },
		"foreign project":        func(f *ReworkAdmissionFacts) { f.Turn.Policy.ProjectID = "other" },
		"stale permission":       func(f *ReworkAdmissionFacts) { f.Turn.Policy.PermVersion-- },
		"outside scope":          func(f *ReworkAdmissionFacts) { f.RequestedScope = scope("elsewhere") },
		"expired":                func(f *ReworkAdmissionFacts) { f.Deadline = now },
		"no drain":               func(f *ReworkAdmissionFacts) { f.DrainSeq = 0 },
		"no release":             func(f *ReworkAdmissionFacts) { f.ReleaseSeq = 0 },
		"no session":             func(f *ReworkAdmissionFacts) { f.Agent.ACPSessionID = "" },
		"pending interruption":   func(f *ReworkAdmissionFacts) { f.PendingControl = true },
		"pending publication":    func(f *ReworkAdmissionFacts) { f.PendingEffect = true },
		"closed todo":            func(f *ReworkAdmissionFacts) { f.OpenTodo = false },
		"candidate advanced":     func(f *ReworkAdmissionFacts) { f.Candidate.Version++ },
		"conflict":               func(f *ReworkAdmissionFacts) { f.Candidate.State = MergeConflict },
		"owner instruction for queued candidate": func(f *ReworkAdmissionFacts) {
			f.Instruction.Kind, f.Candidate.State = "owner_instruction", MergeQueued
		},
		"unverified instructions":         func(f *ReworkAdmissionFacts) { f.Instruction.SourceSeq-- },
		"instruction for prior candidate": func(f *ReworkAdmissionFacts) { f.Instruction.Pin.Version-- },
		"unqualified combination":         func(f *ReworkAdmissionFacts) { f.Combination.CLI = "different" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFacts()
			edit(&f)
			if err := CheckReworkAdmission(now, pin, f, qualified); err == nil {
				t.Fatal("unsafe admission")
			}
		})
	}
}
