package guestwork

import (
	"bytes"
	"strings"
)

const agentDiagnosticPrefix = "sous-diag "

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
		"verification_failed", "runner_exit_failed", "runner_exit_ok", "agent_copy_pin_drift", "agent_fence_unproven":
	default:
		return
	}
	if d.count == len(d.tail) {
		copy(d.tail[:], d.tail[1:])
		d.count--
	}
	d.tail[d.count] = agentDiagnosticPrefix + code + "\n"
	d.count++
}

func (d *AgentDiagnosticTail) String() string { return strings.Join(d.tail[:d.count], "") }
