package localrun

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

// AgentVerifyPolicy is resolved by the trusted host runner, never forwarded
// from a tool or accepted as CLI flags.
type AgentVerifyPolicy struct {
	Command string
	Timeout time.Duration
	Version int64
}

func (p AgentVerifyPolicy) Valid() bool {
	return p.Version > 0 && p.Timeout > 0 && p.Timeout <= 10*time.Minute && guestwork.Command(p.Command)
}

func (p AgentVerifyPolicy) Binding(tree string) AgentVerifyBinding {
	sum := sha256.Sum256([]byte(p.Command))
	return AgentVerifyBinding{TreeOID: tree, PolicyVersion: p.Version, CommandSHA256: hex.EncodeToString(sum[:]), TimeoutMillis: p.Timeout.Milliseconds()}
}

type AgentVerifyBinding struct {
	TreeOID       string `json:"tree_oid"`
	PolicyVersion int64  `json:"policy_version"`
	CommandSHA256 string `json:"command_sha256"`
	TimeoutMillis int64  `json:"timeout_ms"`
}

// AgentVerifyReceipt is host-produced evidence for one exact prospective tree.
// It is not an agent result and cannot authorize a different tree.
type AgentVerifyReceipt struct {
	Binding  AgentVerifyBinding `json:"binding"`
	ExitCode int                `json:"exit_code"`
}

const (
	AgentVerifyFencePrefix = ".ws-verify-session-"
	AgentVerifyRuntimeLock = ".ws-verification.lock"
)

var ErrAgentVerifyUnproven = errors.New("agent_verify_unproven")
