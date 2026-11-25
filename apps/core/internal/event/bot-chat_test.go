package event

import (
	"encoding/json"
	"testing"
)

func TestBotTodoChangedReasonCodeJSON(t *testing.T) {
	p := BotTodoChangedPayload{TodoID: "ask:question", Kind: "ask", SourceID: "question", ConversationID: "child", MessageID: "question", Action: "remove"}
	for _, reason := range []string{"", BotTodoReasonStopped} {
		p.ReasonCode = reason
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		value, present := fields["reason_code"]
		if reason == "" && present || reason != "" && string(value) != `"stopped"` {
			t.Fatalf("unexpected reason_code in %s", raw)
		}
		var got BotTodoChangedPayload
		if err := json.Unmarshal(raw, &got); err != nil || got != p {
			t.Fatalf("todo round trip: got %+v, want %+v, err %v", got, p, err)
		}
	}
}
