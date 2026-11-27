package leadagent

import (
	"slices"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

func TestBotMergeStatusPermissions(t *testing.T) {
	f := newBotToolFixture(t, BotToolOptions{})
	for _, tc := range []struct {
		lead bool
		mode botchat.TurnMode
		want bool
	}{
		{true, botchat.ModeChat, true}, {true, botchat.ModeTriage, false}, {false, botchat.ModeChat, false},
	} {
		b := f.sup
		if tc.lead {
			b = f.lead
		}
		specs, err := f.registry.Specs(f.ctx, b, tc.mode)
		if got := slices.ContainsFunc(specs, func(s provider.ToolSpec) bool { return s.Name == botchat.ToolMergeStatus }); err != nil || got != tc.want {
			t.Fatalf("bot=%s mode=%s exposes merge_status=%t, want %t (%v)", b.ID, tc.mode, got, tc.want, err)
		}
	}
	const args = `{"by":"task_id","value":"unknown"}`
	c := f.main(f.sup)
	seq := f.message(c, "sup-merge", "user", "Merge status?", nil)
	turn := f.start(f.sup, c, "sup-merge", seq, botchat.ModeChat, botchat.Instruction)
	f.reject(turn, botchat.ToolMergeStatus, args, botchat.ErrDenied)

	c = f.main(f.lead)
	seq = f.message(c, "lead-merge", "user", "Merge status?", nil)
	turn = f.start(f.lead, c, "lead-merge", seq, botchat.ModeChat, botchat.Instruction)
	if out := f.ok(turn, botchat.ToolMergeStatus, args); out != `{"matches":[]}` {
		t.Fatalf("unknown task: %s", out)
	}
	f.reject(turn, botchat.ToolMergeStatus, `{"by":"task_id","value":"unknown","project_id":"q"}`, botchat.ErrInvalid)
	for _, path := range []string{`/host/path`, `../q/file`, `C:\\work\\file`, `.git/config`} {
		f.reject(turn, botchat.ToolMergeStatus, `{"by":"path","value":"`+path+`"}`, botchat.ErrInvalid)
	}
}
