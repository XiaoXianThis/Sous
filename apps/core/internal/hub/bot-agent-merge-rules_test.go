package hub

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestDesktopBotMergePermissionKeepsDefaultAndRoleFloor(t *testing.T) {
	for _, tc := range []struct {
		name, kind, config string
		active, execute    bool
		want               bool
	}{
		{"missing", "lead", `{}`, true, true, false},
		{"off", "lead", `{"auto_merge":false}`, true, true, false},
		{"malformed", "lead", `{"auto_merge":"true"}`, true, true, false},
		{"unknown key", "lead", `{"AUTO_MERGE":true}`, true, true, false},
		{"explicit", "lead", `{"auto_merge":true}`, true, true, true},
		{"archived", "lead", `{"auto_merge":true}`, false, true, false},
		{"no work", "lead", `{"auto_merge":true}`, true, false, false},
		{"supervisor", "supervisor", `{"auto_merge":true}`, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := store.Bot{Kind: tc.kind, ProjectID: "project", Perms: json.RawMessage(tc.config)}
			perms := botchat.BotPerms{Active: tc.active}
			if tc.execute {
				perms.Operations = []botchat.Operation{botchat.OpDelegate, botchat.OpExecute}
			}
			applyDesktopBotMergePermission(row, &perms)
			if perms.AutoMerge != tc.want || slices.Contains(perms.Operations, botchat.OpAutoMerge) != tc.want {
				t.Fatalf("auto-merge policy: %+v, want enabled=%t", perms, tc.want)
			}
		})
	}
}
