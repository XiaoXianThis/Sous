//go:build sous_bot_live_test

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acp"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestCodexQualificationUsesLeasedFixture(t *testing.T) {
	for _, role := range []botchat.Role{botchat.RoleSupervisor, botchat.RoleLead} {
		t.Run(string(role), func(t *testing.T) {
			st, err := store.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			p := scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
				res := botText("unpublished fixture text")
				res.Usage = provider.Usage{InputTokens: 11, OutputTokens: 4, CachedTokens: 2}
				return res, nil
			})
			guest := codexTestGuest(func(ctx context.Context, c *acp.Conn, p botdriver.Prompt) (any, error) {
				var inbox struct{ Items []store.InboxItem }
				if p.Profile.Role != string(role) || json.Unmarshal(p.Turn.Inbox, &inbox) != nil || len(inbox.Items) != 1 || inbox.Items[0].Authority != "instruction" {
					return nil, errors.New("wrong fixture role or inbox")
				}
				out, err := codexModelRequest(ctx, c, "/v1/responses", `{"input":"fixture"}`)
				if err != nil || out.Status != 200 {
					return nil, fmt.Errorf("qualification proxy status=%d: %v", out.Status, err)
				}
				var reply botdriver.ToolReply
				args, _ := json.Marshal(botchat.ReplyArgs{Ref: inbox.Items[0].ID, Body: "qualification ok"})
				if err := c.Call(ctx, botdriver.MethodTool, botdriver.ToolRequest{Name: "reply", Args: args}, &reply); err != nil || reply.IsError {
					return nil, fmt.Errorf("qualification reply %+v: %v", reply, err)
				}
				return botdriver.Result{StopReason: "end_turn"}, nil
			})
			if err := QualifyCodexTurn(t.Context(), eventlog.New(st, event.NewBus()), p, "test", role, guest, func() bool { return true }); err != nil {
				t.Fatal(err)
			}
			evs, err := st.AuditEventsSince(t.Context(), 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			var usage int
			for _, ev := range evs {
				if ev.Type != event.UsageRecorded {
					continue
				}
				var u event.UsagePayload
				if ev.Decode(&u) != nil || u.Role != string(role) || u.BotID == "" || u.TurnNo != 1 || u.RequestNo != 1 || u.InputTokens != 11 || u.OutputTokens != 4 || u.CachedTokens != 2 {
					t.Fatalf("bad usage: %+v", u)
				}
				usage++
			}
			if usage != 1 {
				t.Fatalf("got %d usage records, want 1", usage)
			}
		})
	}
}
