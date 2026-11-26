package guestwork

import (
	"io"
	"strings"
	"testing"
)

func TestAgentDiagnosticTail(t *testing.T) {
	var tail AgentDiagnosticTail
	_, _ = io.WriteString(&tail, "sous-diag baseline_failed\n")
	_, _ = io.WriteString(&tail, strings.Repeat("sous-diag acp_stderr_network\n", 7))
	_, _ = io.WriteString(&tail, strings.Repeat("x", 8192))
	_, _ = io.WriteString(&tail, "sous-diag runner_exit_failed\n/private/path secret\nsous-diag example-secret\nsous-diag runner_exit_ok with /private/path\n")
	_, _ = io.WriteString(&tail, "sous-dia")
	_, _ = io.WriteString(&tail, "g acp_stderr_auth\nsous-diag runner_exit_ok") // No final newline.
	want := strings.Repeat("sous-diag acp_stderr_network\n", 7) + "sous-diag acp_stderr_auth\n"
	if got := tail.String(); got != want {
		t.Fatalf("diagnostic tail = %q, want %q", got, want)
	}
}

func TestAgentTurnCodeRecord(t *testing.T) {
	longest := AgentTurnCode(5000, 5000, 5000, 5000, "max_turn_requests")
	if longest != "acp_turn m=999 r=999 t=999 u=999 s=max_turn_requests" || len(agentDiagnosticPrefix+longest) > 64 {
		t.Fatalf("longest turn code = %q (%d bytes with prefix)", longest, len(agentDiagnosticPrefix+longest))
	}
	if got := AgentTurnCode(-1, 0, 2, 3, "secret text"); got != "acp_turn m=0 r=0 t=2 u=3 s=none" {
		t.Fatalf("unknown stop reason not normalized: %q", got)
	}
	var tail AgentDiagnosticTail
	_, _ = io.WriteString(&tail, "sous-diag "+longest+"\n")
	for _, bad := range []string{
		"acp_turn m=01 r=0 t=0 u=0 s=end_turn",
		"acp_turn m=1000 r=0 t=0 u=0 s=end_turn",
		"acp_turn m=0 r=0 t=0 u=0 s=end_turn secret",
		"acp_turn m=0 r=0 t=0 u=0 s=other",
		"acp_turn m=0 t=0 r=0 u=0 s=end_turn",
	} {
		_, _ = io.WriteString(&tail, "sous-diag "+bad+"\n")
	}
	tail.Record(AgentTurnCode(0, 0, 0, 1, "end_turn"))
	want := "sous-diag " + longest + "\nsous-diag acp_turn m=0 r=0 t=0 u=1 s=end_turn\n"
	if got := tail.String(); got != want {
		t.Fatalf("turn records = %q, want %q", got, want)
	}
}
