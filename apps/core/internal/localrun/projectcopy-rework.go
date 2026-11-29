package localrun

// AgentReworkCopyPin is supplied by the host from the durable rework intent
// and the held execution lease. InputOID is a host-built clean merge commit
// with parents TargetOID and SourceCandidateOID, not a Guest-supplied commit.
type AgentReworkCopyPin struct {
	IntentSeq, RuntimeEpoch                               int64
	LeaseID                                               string
	OldBaseline                                           AgentCopyBaseline
	OldCheckpointDigest                                   string
	TargetOID, SourceCandidateOID, InputOID, InputTreeOID string
}

// AgentReworkCopyReceipt is host-only preparation evidence. It does not
// authorize a mount and carries no caller-selectable filesystem path.
type AgentReworkCopyReceipt struct {
	Pin                               AgentReworkCopyPin
	Baseline                          AgentCopyBaseline
	InputManifestDigest, WorkIdentity string
}
