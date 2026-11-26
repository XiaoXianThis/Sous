package guestwork

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
)

const agentDiagnosticPrefix = "sous-diag "

// agentTurnCount is the only parameterized record: per-turn ACP update counts
// (message chunks, thought chunks, tool calls, all updates) and the stop
// reason. It carries no text. The longest record fits the 64-byte line.
var agentTurnCount = regexp.MustCompile(`^acp_turn m=(0|[1-9][0-9]{0,2}) r=(0|[1-9][0-9]{0,2}) t=(0|[1-9][0-9]{0,2}) u=(0|[1-9][0-9]{0,2}) s=(end_turn|max_tokens|max_turn_requests|refusal|cancelled|none)$`)

// AgentTurnCode formats the per-turn count record. Counts are capped at 999
// and an unknown stop reason is recorded as none.
func AgentTurnCode(messages, thoughts, tools, updates int, stop string) string {
	c := func(n int) int { return max(0, min(n, 999)) }
	switch stop {
	case "end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled":
	default:
		stop = "none"
	}
	return fmt.Sprintf("acp_turn m=%d r=%d t=%d u=%d s=%s", c(messages), c(thoughts), c(tools), c(updates), stop)
}

// AgentDiagnosticTail keeps only complete, allowlisted records from stderr.
// No subprocess text (including unknown lines around a record) is retained.
type AgentDiagnosticTail struct {
	line  [64]byte
	n     int
	drop  bool
	tail  [8]string
	count int
}

func (d *AgentDiagnosticTail) Write(p []byte) (int, error) {
	size := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		n := len(p)
		if i >= 0 {
			n = i
		}
		if n > len(d.line)-d.n {
			d.drop = true
		} else if !d.drop {
			d.n += copy(d.line[d.n:], p[:n])
		}
		p = p[n:]
		if i >= 0 {
			if !d.drop {
				if code, ok := strings.CutPrefix(string(d.line[:d.n]), agentDiagnosticPrefix); ok {
					d.Record(code)
				}
			}
			d.n, d.drop = 0, false
			p = p[1:]
		}
	}
	return size, nil
}

func (d *AgentDiagnosticTail) Record(code string) {
	switch code {
	case "acp_stderr_auth", "acp_stderr_network", "acp_stderr_permission", "acp_stderr_unclassified",
		"agent_session_failed", "baseline_command_not_found", "baseline_failed", "verification_command_not_found",
		"verification_failed", "runner_exit_failed", "runner_exit_ok", "agent_copy_pin_drift", "agent_fence_unproven",
		"agent_started", "agent_working", "terminal_wait_timeout", "agent_terminal",
		FailureVMStart, FailureImage, FailureCopy, FailureNetwork, FailureAgentInstall, FailureRuntime:
	default:
		if !agentTurnCount.MatchString(code) {
			return
		}
	}
	if d.count == len(d.tail) {
		copy(d.tail[:], d.tail[1:])
		d.count--
	}
	d.tail[d.count] = agentDiagnosticPrefix + code + "\n"
	d.count++
}

func (d *AgentDiagnosticTail) FailureCode() string {
	for i := d.count - 1; i >= 0; i-- {
		code := strings.TrimSuffix(strings.TrimPrefix(d.tail[i], agentDiagnosticPrefix), "\n")
		if IsFailureCode(code) {
			return code
		}
	}
	return ""
}

func (d *AgentDiagnosticTail) String() string { return strings.Join(d.tail[:d.count], "") }
