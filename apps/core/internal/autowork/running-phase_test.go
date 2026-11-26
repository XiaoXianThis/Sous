package autowork

import (
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// Agent work stores 正在准备安全环境 once; the view must follow its progress.
func TestRunningPhaseFollowsAgentProgress(t *testing.T) {
	const start = "正在准备安全环境"
	agent := store.BotAgentWorkProtocol
	for _, c := range []struct {
		protocol, state, stage, want string
	}{
		{agent, StateRunning, "", start},
		{agent, StateRunning, "copy_ready", start},
		{agent, StateRunning, store.AgentProgressStarted, phaseLabel("execute")},
		{agent, StateRunning, store.AgentProgressWorking, phaseLabel("execute")},
		{agent, StateRunning, store.AgentProgressStalled, "助手暂时没有新进展"},
		{agent, StateRunning, store.AgentProgressTerminal, phaseLabel("verify")},
		{agent, StateDone, store.AgentProgressTerminal, start},
		{"", StateRunning, store.AgentProgressWorking, start},
	} {
		if got := RunningPhase(c.protocol, c.state, start, c.stage); got != c.want {
			t.Errorf("%q %s %q: got %q, want %q", c.protocol, c.state, c.stage, got, c.want)
		}
	}
}
