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
