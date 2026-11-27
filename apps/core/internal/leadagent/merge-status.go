package leadagent

import (
	"encoding/json"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// Both selectors are required, so Responses can use its normal declaration
// without converting an optional field into a required one.
var mergeStatusSpec = provider.ToolSpec{
	Name:        botchat.ToolMergeStatus,
	Description: "只读查询本项目已记录的任务及合并事实。task_id 查任务及其最新候选；candidate 查候选（任务ID:版本号、完整提交哈希或完整候选分支 ref）；path 查涉及该项目相对文件路径的候选（精确匹配）。无匹配不等于未合并。approved 不是 merged。",
	Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"required":["by","value"],"properties":{"by":{"type":"string","enum":["task_id","candidate","path"]},"value":{"type":"string","minLength":1,"maxLength":1024}}}`),
}

func botMergeStatus(w *store.Writer, p botchat.BotPerms, raw json.RawMessage, execute bool) (string, error) {
	if p.ProjectID == "" || !botchat.CanRead(p, botchat.ReadTarget{Kind: botchat.ReadTask, ProjectID: p.ProjectID, Visible: true}) {
		return "", botchat.ErrDenied
	}
	var args struct{ By, Value string }
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", botchat.ErrInvalid
	}
	if !store.ValidMergeStatusSelector(args.By, args.Value) {
		return "", &botchat.ArgumentError{Pointer: "/value", Rule: "selector", Expectation: "Use a task ID, candidate reference, or clean project-relative file path matching by."}
	}
	if !execute {
		return "", nil
	}
	result, err := w.ProjectMergeStatus(p.ProjectID, args.By, args.Value)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(result)
	return string(body), err // The bot loop applies the normal trust=data envelope.
}
