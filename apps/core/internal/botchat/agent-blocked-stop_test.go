package botchat

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// Blocked work with an expired grant and no ACP session must still be
// closable by its owner, without widening any other control.
func TestUserStopsBlockedAgentWithExpiredGrant(t *testing.T) {
	f := newAgentFixture(t)
	prior := Scope{Objects: []ObjectRef{{Type: ObjectProject, ID: "p"}}, Operations: []Operation{OpExecute}, Paths: []string{"src"}}
	f.grantControl(prior)
	f.db.agent.ACPSessionID, f.db.agent.State = "", "blocked"
	f.clock.Add(2 * time.Hour.Milliseconds())
	stop := func(key string) (PostedMessage, error) {
		return f.PostUser(f.ctx, f.child.ID, UserMessage{ClientMessageID: key, Kind: KindStop, DelegationID: f.agent.DelegationID, Body: "close it"})
	}
	if _, err := stop("no-hook"); !errors.Is(err, ErrStaleVersion) {
		t.Fatalf("expired grant accepted a stop without the blocked gate: %v", err)
	}
	refused := errors.New("not blocked")
	var gate error = refused
	f.Agents.StopBlocked = func(_ context.Context, _ *store.Writer, a store.AgentRef) error {
		if a.ID != f.agent.ID {
			return ErrDenied
		}
		return gate
	}
	if _, err := stop("refused"); !errors.Is(err, ErrStaleVersion) {
		t.Fatalf("a refused blocked gate still admitted the stop: %v", err)
	}
	gate = nil
	if _, err := f.PostUser(f.ctx, f.child.ID, UserMessage{ClientMessageID: "steer", Kind: KindSteer, DelegationID: f.agent.DelegationID, Body: "keep going"}); err == nil {
		t.Fatal("blocked gate admitted a steer")
	}
	lead := ControlRequest{Actor: Actor{Kind: ActorBot, ID: f.main.BotID}, Kind: KindStop, DelegationID: f.agent.DelegationID, Body: "lead stop"}
	if _, err := f.Log.Write(f.ctx, func(w *store.Writer) error { _, err := f.AppendControl(f.ctx, w, lead); return err }); err == nil {
		t.Fatal("blocked gate admitted a lead stop")
	}
	p, err := stop("close")
	if err != nil || p.MessageID == "" {
		t.Fatalf("owner could not close blocked work: %+v / %v", p, err)
	}
	d, err := f.Log.Store.BotDelegation(f.ctx, f.agent.DelegationID)
	if err != nil || d.State != string(DelegationStopped) || d.Revision != 2 {
		t.Fatalf("stop was not recorded: %+v / %v", d, err)
	}
	if _, err := stop("again"); !errors.Is(err, ErrStaleVersion) {
		t.Fatalf("stopped delegation accepted a second stop: %v", err)
	}
}
