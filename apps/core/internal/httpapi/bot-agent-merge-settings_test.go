package httpapi_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestP3BotAutoMergePermissionIsVersionedAndDesktopOnly(t *testing.T) {
	for _, active := range []bool{false, true} {
		name := "P2"
		if active {
			name = "P3"
		}
		t.Run(name, func(t *testing.T) {
			e := botEnvWith(t, ":memory:", true, func(s *httpapi.Server, log *eventlog.Log) {
				s.BotPermissions = func(_ context.Context, row store.Bot) (botchat.BotPerms, error) {
					return botchat.BotPerms{Active: true, AutoMerge: botchat.RequestedAutoMerge(row)}, nil
				}
				s.BotAgents.Merge = &p3Fixture{}
				if active {
					if _, err := log.Write(t.Context(), func(w *store.Writer) error { return w.EnableBotAgents() }); err != nil {
						t.Fatal(err)
					}
				}
			})
			c := mainBotConversation(t, e, "p-one")
			path := "/api/v1/bots/" + c.BotID + "/permissions"
			patch := func(version int64, changes map[string]any, out any) int {
				return e.do(t, "PATCH", path, map[string]any{"version": version, "changes": changes}, out)
			}
			if code := patch(1, map[string]any{"auto_merge": true}, nil); code != 401 {
				t.Fatalf("anonymous update returned %d", code)
			}
			e.login(t)
			b, err := e.log.Store.Bot(t.Context(), c.BotID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.log.Append(t.Context(), event.New(event.BotPut, event.ActorUser, "", event.BotPutPayload{
				BotID: b.ID, Perms: json.RawMessage(`{"fixture_other":true}`), ExpectedPermVersion: &b.PermVersion,
			})); err != nil {
				t.Fatal(err)
			}
			var view struct {
				Permissions struct {
					Version     int64
					Unsupported []string
					Requested   struct {
						AutoMerge bool `json:"auto_merge"`
					}
					Effective struct {
						AutoMerge bool `json:"auto_merge"`
					}
				}
			}
			if code := e.do(t, "GET", path, nil, &view); code != 200 || view.Permissions.Requested.AutoMerge || view.Permissions.Effective.AutoMerge ||
				slices.Contains(view.Permissions.Unsupported, "auto_merge") == active {
				t.Fatalf("initial permissions: code=%d, %+v", code, view)
			}
			version := view.Permissions.Version
			if code := patch(version, map[string]any{"auto_merge": true, "max_parallel": 2}, nil); code != 422 {
				t.Fatalf("mixed unsupported changes returned %d", code)
			}
			code := patch(version, map[string]any{"auto_merge": true}, &view)
			if !active {
				if code != 422 {
					t.Fatalf("P2 accepted permission update: %d", code)
				}
				return
			}
			if code != 200 || !view.Permissions.Requested.AutoMerge || !view.Permissions.Effective.AutoMerge || view.Permissions.Version != version+1 {
				t.Fatalf("opt-in: code=%d, %+v", code, view)
			}
			if code := patch(version, map[string]any{"auto_merge": false}, nil); code != 409 {
				t.Fatalf("stale opt-out returned %d", code)
			}
			if code := patch(version+1, map[string]any{"auto_merge": false}, &view); code != 200 || view.Permissions.Requested.AutoMerge ||
				view.Permissions.Effective.AutoMerge || view.Permissions.Version != version+2 {
				t.Fatalf("opt-out: code=%d, %+v", code, view)
			}
			if row, err := e.log.Store.Bot(t.Context(), b.ID); err != nil || string(row.Perms) != `{"auto_merge":false,"fixture_other":true}` {
				t.Fatalf("permission update lost other preferences: %s, err=%v", row.Perms, err)
			}
		})
	}
}
