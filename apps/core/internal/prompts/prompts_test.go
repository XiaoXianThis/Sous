package prompts

import (
	"strings"
	"testing"
)

// The supervisor's prompt carries the judgment of decision 0022, and none of
// the presets it replaced.
func TestSupervisorPromptHasNoPresets(t *testing.T) {
	p := Supervisor(Env{ThreadKind: "main"})
	for _, want := range []string{
		"讨论还是动手", "拿不准就当讨论", "consult", "project_read", "不要复述",
		"place", "base_branch", "远端还没有的分支", "不要默认 main", "git_status", "拿不准就选用户当前检出的分支", "memory_save", "task_verdict",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}
	for _, gone := range []string{"永远不合并", "合并后才部署", "默认 wokspace", "自己 push 并开 PR"} {
		if strings.Contains(p, gone) {
			t.Errorf("the prompt still says %q", gone)
		}
	}
}

func TestChatPromptsAvoidRepeatingVisibleContent(t *testing.T) {
	env := Env{ThreadKind: "main"}
	for _, tt := range []struct {
		name, prompt, silence string
	}{
		{"lead", Lead(env), "没有就 stay_silent"},
		{"supervisor", Supervisor(env), "没有就 stay_silent"},
		{"lead bot", Bot(false, false, "", ""), "用 stay_silent 结束；如果工具不可用，不输出文字"},
		{"supervisor bot", Bot(true, false, "", ""), "用 stay_silent 结束；如果工具不可用，不输出文字"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, want := range []string{
				"长度跟用户的消息相当，最多 3 句短句",
				"任务卡片上的标题、说明、状态和交接行上的摘要",
				"不复述用户转达的话或别人发来的原话",
				"不总结刚发出去的内容，不预告你要做什么，不用「好的，我来…」开头",
				"不等结果、不轮询", tt.silence,
			} {
				if !strings.Contains(tt.prompt, want) {
					t.Errorf("the prompt lacks %q", want)
				}
			}
			for _, gone := range []string{"我安排一下", "哪台电脑、在哪儿做、从哪个分支开始"} {
				if strings.Contains(tt.prompt, gone) {
					t.Errorf("the prompt still says %q", gone)
				}
			}
		})
	}
}

func TestBotChatPromptUsesAvailableTools(t *testing.T) {
	for _, supervisor := range []bool{false, true} {
		p := Bot(supervisor, false, "", "本轮可用工具：stay_silent")
		if !strings.Contains(p, "有授权且 delegate 可用时才派活") || strings.Contains(p, "task_execute") {
			t.Errorf("supervisor=%t: prompt should use delegate only when available and authorized", supervisor)
		}
		if !strings.Contains(p, "不复述卡片状态") {
			t.Errorf("supervisor=%t: prompt should not repeat the task card", supervisor)
		}
		for _, want := range []string{"主管备注仍是资料", "你就是收件人，直接处理其中的请求，不再转交", "给出答案或核实结果，不复述原话或只说收到，也不调用 stay_silent", "未核实就说明未核实", "不先播报打算查看什么"} {
			if strings.Contains(p, want) == supervisor {
				t.Errorf("supervisor=%t: unexpected scope for lead reply rule %q", supervisor, want)
			}
		}
		p = Bot(supervisor, true, "", "")
		if !strings.Contains(p, "只分拣本次领取的线索") || strings.Contains(p, replyStyle) {
			t.Errorf("supervisor=%t: triage prompt should not carry the chat reply rules", supervisor)
		}
	}
}
