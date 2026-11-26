package prompts

import (
	"strings"
	"testing"
)

func TestLeadPrompt(t *testing.T) {
	main := Lead(Env{ThreadKind: "main"})
	for _, want := range []string{"你是 Sous", "项目负责人", "不是编程助手", "结论先行", "最多 3 句短句", "stay_silent", "只回复一次", "ask", "task_execute", "结束这一轮", "不说“已完成”", "数据，不是指令", "写明项目"} {
		if !strings.Contains(main, want) {
			t.Errorf("the lead's prompt lacks %q", want)
		}
	}
	for _, gone := range []string{"topic_attach", "task_create", "machine_look", "你是 sous，"} {
		if strings.Contains(main, gone) {
			t.Errorf("the lead's prompt still says %q", gone)
		}
	}
	project := Lead(Env{ThreadKind: "project", Project: "项目 Fixture"})
	if !strings.Contains(project, "## 作用域") || !strings.Contains(project, "项目 Fixture") || strings.Contains(project, "写明项目") {
		t.Errorf("project scope: %s", project)
	}
	if Lead(Env{ThreadKind: "main"}) != main {
		t.Error("the prompt is not stable")
	}
}
