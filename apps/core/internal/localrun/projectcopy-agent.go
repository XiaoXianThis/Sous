package localrun

import (
	"errors"
	"time"
)

var (
	ErrAgentCopyPinDrift  = errors.New("agent_copy_pin_drift")
	ErrAgentFenceUnproven = errors.New("agent_fence_unproven")
	ErrAgentDetachedHead  = errors.New("detached_head")
)

const (
	ProjectCheckpointLimit   = 2048
	DefaultCopyRetentionDays = 7
)

// CopyRetentionDue deliberately leaves unknown or unconsumed state alone.
// The work service passes its workspace setting and authoritative evidence;
// a second live-copy/epoch check is still required under the copy lock.
func CopyRetentionDue(now, terminalAt time.Time, days int, drained, unconsumedEvidence, openDelegation bool) bool {
	if terminalAt.IsZero() || !drained || unconsumedEvidence || openDelegation {
		return false
	}
	return !now.Before(CopyRetentionDeadline(terminalAt, days))
}

// CopyRetentionDeadline is also used when persisting RetainUntil. Missing or
// invalid workspace settings use the same seven-day default at both gates.
func CopyRetentionDeadline(terminalAt time.Time, days int) time.Time {
	if terminalAt.IsZero() {
		return time.Time{}
	}
	if days <= 0 {
		days = DefaultCopyRetentionDays
	}
	return terminalAt.AddDate(0, 0, days)
}

type AgentCopyMode string

const (
	AgentCopyGitWrite   AgentCopyMode = "isolated_rw"
	AgentCopyReadOnly   AgentCopyMode = "shared_ro"
	AgentCopyPlainWrite AgentCopyMode = "serial_rw"

	// AgentCopyDetachedTarget is a defensive sentinel for legacy records,
	// never a target for a new session, write-back, or approval.
	AgentCopyDetachedTarget = "HEAD"
)

// AgentCopySpec is made from a verified workspace grant and durable copy
// intent. PhysicalKey and BaseOID are the admitted pin. An initial probe
// may omit them; on resume BaseOID must match the retained copy's receipt,
// not the current target tip.
type AgentCopySpec struct {
	Home, Project, Agent, Source, SourceIdentity string
	PhysicalKey, TargetRef, BaseOID              string
	Mode                                         AgentCopyMode
	ReviewTargetOID                              string // initial launch only: checked-out commit before adding the reviewed candidate
	ConflictInputOID                             string // initial work tree only; BaseOID remains the latest target
}

type AgentCopyBaseline struct {
	PhysicalKey, TargetRef, BaseOID, ManifestDigest string
}

type AgentCopyCheckpoint struct {
	ManifestDigest string
	Paths          []string
}

type CopyRetentionState struct {
	TerminalAt                                  time.Time
	Days                                        int
	Drained, UnconsumedEvidence, OpenDelegation bool
}

// PermitCopyRetirement must hold the durable copy/epoch authorization while
// invoking remove. A service should persist a retirement intent before calling
// the host; a crash may leave a tombstone for reconciliation.
type PermitCopyRetirement func(remove func(CopyRetentionState) error) error
