//go:build sous_bot_live_test

package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acp"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// In-memory wire only: check the fixture and force a follow-up in the silence
// case. This does not establish whether the real CLI makes a follow-up.
func TestCodexOfflineAcceptanceFixtures(t *testing.T) {
	for _, role := range []botchat.Role{botchat.RoleSupervisor, botchat.RoleLead} {
		t.Run("silence/"+string(role), func(t *testing.T) {
			obs, err := QualifyCodexSilence(t.Context(), acceptanceLog(t), role, acceptancePeer(t, "stay_silent"))
			if err != nil || obs.Responses != 2 || obs.Fenced != 1 || obs.DriverErr != nil {
				t.Fatalf("silence observation %+v: %v", obs, err)
			}
		})
	}
	t.Run("collaboration/lead", func(t *testing.T) {
		if err := QualifyCodexCollaboration(t.Context(), acceptanceLog(t), acceptancePeer(t, acceptanceTool)); err != nil {
			t.Fatal(err)
		}
	})
}

func acceptanceLog(t *testing.T) *eventlog.Log {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return eventlog.New(st, event.NewBus())
}

func acceptancePeer(t *testing.T, tool string) codexTestGuest {
	return func(ctx context.Context, c *acp.Conn, p botdriver.Prompt) (result any, failure error) {
		defer func() {
			if failure != nil {
				t.Error(failure)
			}
		}()
		wire, err := json.Marshal(p.Turn)
		if err != nil {
			return nil, err
		}
		var catalog []provider.ToolSpec
		if err := c.Call(ctx, botdriver.MethodTools, nil, &catalog); err != nil {
			return nil, err
		}
		if len(catalog) != 1 || catalog[0].Name != tool {
			return nil, fmt.Errorf("wrong Hub catalog: %+v", catalog)
		}
		functions := []map[string]any{{"type": "function", "name": tool, "parameters": catalog[0].Schema}}
		first := map[string]any{
			"input": "Hub turn envelope:\n" + string(wire),
			"tools": []map[string]any{{"type": "namespace", "name": "mcp__sous", "tools": functions}},
		}
		raw, err := json.Marshal(first)
		if err != nil {
			return nil, err
		}
		out, err := codexModelRequest(ctx, c, "/v1/responses", string(raw))
		if err != nil || out.Status != 200 {
			return nil, fmt.Errorf("first model: %d %s (%v)", out.Status, out.Body, err)
		}
		var res struct {
			Output []struct {
				Type, Name, Arguments string
				CallID                string `json:"call_id"`
			}
		}
		if err := json.Unmarshal(out.Body, &res); err != nil {
			return nil, err
		}
		if len(res.Output) != 1 || res.Output[0].Type != "function_call" || res.Output[0].Name != tool || res.Output[0].CallID != acceptanceCallID {
			return nil, fmt.Errorf("wrong function response: %s", out.Body)
		}
		var reply botdriver.ToolReply
		err = c.Call(ctx, botdriver.MethodTool, botdriver.ToolRequest{Name: tool, Args: json.RawMessage(res.Output[0].Arguments)}, &reply)
		if err != nil || reply.IsError {
			return nil, fmt.Errorf("tool receipt %+v: %v", reply, err)
		}
		next, err := json.Marshal(map[string]any{"input": []any{map[string]any{"type": "function_call_output", "call_id": acceptanceCallID, "output": reply.Content}}})
		if err != nil {
			return nil, err
		}
		out, err = codexModelRequest(ctx, c, "/v1/responses", string(next))
		if err != nil {
			return nil, err
		}
		if tool == "stay_silent" {
			if out.Status != 409 || !strings.Contains(string(out.Body), "turn_closed") {
				return nil, fmt.Errorf("post-silence inference not fenced: %d %s", out.Status, out.Body)
			}
		} else if out.Status != 200 || !strings.Contains(string(out.Body), acceptanceTail) {
			return nil, fmt.Errorf("collaboration continuation: %d %s", out.Status, out.Body)
		}
		return botdriver.Result{StopReason: "end_turn"}, nil
	}
}
