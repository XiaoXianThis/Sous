package botwork

import (
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
)

func TestDelegateReceiptDoesNotInferProgress(t *testing.T) {
	for state, want := range map[string]string{
		autowork.StateQueued:          "任务（编号 task-1）已排队，等待调度。",
		autowork.StateWaitingDeps:     "任务（编号 task-1）已登记委派，等待依赖任务完成。",
		autowork.StateAwaitingConfirm: "任务（编号 task-1）已登记委派，正在等待老板确认，请提醒老板。",
		autowork.StateDone:            "任务（编号 task-1）已登记委派。",
	} {
		if got := delegateReceipt("task-1", state); got != want {
			t.Errorf("state %q: receipt = %q, want %q", state, got, want)
		}
	}
}
