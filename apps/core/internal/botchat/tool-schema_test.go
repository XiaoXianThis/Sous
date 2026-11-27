package botchat

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

const schemaScopeFixture = `{"objects":[{"type":"project","id":"web"}],"operations":["execute"],"paths":["app/ui"]}`

func TestParseAllNewTools(t *testing.T) {
	future := testNow.Add(time.Hour).UnixMilli()
	for _, tt := range []struct {
		role  Role
		name  string
		input string
		want  any
	}{
		{RoleLead, "send", `{"to":"bot:sup","kind":"report","body":"  已做好\n","about":[{"type":"task","id":"t"}]}`,
			&SendArgs{To: "bot:sup", Kind: KindReport, Body: "  已做好\n", About: []ObjectRef{{Type: ObjectTask, ID: "t"}}}},
		{RoleLead, "ask", fmt.Sprintf(`{"to":"user","question":"继续？","deadline":%d,"wait":false,"on_expire":"remind_once","options":["是","否"]}`, future),
			&AskArgs{To: "user", Question: "继续？", Deadline: future, OnExpire: "remind_once", Options: []string{"是", "否"}}},
		{RoleLead, "reply", `{"ref":"message","body":"收到"}`, &ReplyArgs{Ref: "message", Body: "收到"}},
		{RoleSupervisor, "delegate", fmt.Sprintf(`{"to":"bot:lead","authorization_id":"g","quote_id":"m","brief":"做这件事","scope":%s,"deadline":%d}`, schemaScopeFixture, future),
			&DelegateArgs{To: "bot:lead", AuthorizationID: "g", QuoteID: "m", Brief: "做这件事", Deadline: future,
				Scope: Scope{Objects: []ObjectRef{web}, Operations: []Operation{OpExecute}, Paths: []string{"app/ui"}}}},
		{RoleLead, "delegate", fmt.Sprintf(`{"helper":"lite","authorization_id":"g","brief":"做这件事","scope":%s,"deadline":%d,"title":"工作","acceptance":"测试通过"}`, schemaScopeFixture, future),
			&DelegateArgs{Helper: "lite", AuthorizationID: "g", Brief: "做这件事", Deadline: future, Title: "工作", Acceptance: "测试通过",
				Scope: Scope{Objects: []ObjectRef{web}, Operations: []Operation{OpExecute}, Paths: []string{"app/ui"}}}},
		{RoleSupervisor, "steer", `{"delegation_id":"d","body":"调整范围"}`, &SteerArgs{DelegationID: "d", Body: "调整范围"}},
		{RoleSupervisor, "stop", `{"delegation_id":"d","reason":"不再需要"}`, &StopArgs{DelegationID: "d", Reason: "不再需要"}},
		{RoleSupervisor, "handoff", `{"message_id":"m","to":"bot:lead","note":"供参考"}`, &HandoffArgs{MessageID: "m", To: "bot:lead", Note: "供参考"}},
		{RoleLead, "thread_read", `{"message_id":"m","before":0}`, &ThreadReadArgs{MessageID: "m", Before: 0, After: 3}},
		{RoleLead, "thread_search", `{"query":"测试"}`, &ThreadSearchArgs{Query: "测试", Limit: 10}},
		{RoleLead, "stay_silent", `{}`, &StaySilentArgs{}},
	} {
		t.Run(string(tt.role)+"/"+tt.name, func(t *testing.T) {
			a, err := ParseTool(tt.role, ModeChat, tt.name, json.RawMessage(tt.input), testNow)
			if err != nil || !reflect.DeepEqual(a, tt.want) {
				t.Fatalf("parse: got %#v, %v; want %#v", a, err, tt.want)
			}
		})
	}
}

func TestParseRejectsAmbiguousOrUnboundedJSON(t *testing.T) {
	future := testNow.Add(time.Minute).UnixMilli()
	ask := func(question, options, expiry string) string {
		return fmt.Sprintf(`{"to":"user","question":%q,"options":%s,"deadline":%d,"wait":false,"on_expire":%q}`, question, options, future, expiry)
	}
	refs, err := json.Marshal([]string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15", "16"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, tool, json string
	}{
		{"forged sender", "send", `{"to":"user","kind":"info","body":"hi","sender":"user"}`},
		{"forged authority", "send", `{"to":"user","kind":"info","body":"hi","authority":"instruction"}`},
		{"wrong send kind", "send", `{"to":"user","kind":"delegate","body":"hi"}`},
		{"host not a recipient", "send", `{"to":"device:mac","kind":"info","body":"hi"}`},
		{"wrong about type", "send", `{"to":"user","kind":"info","body":"hi","about":[{"type":"project","id":"web"}]}`},
		{"nested unknown", "send", `{"to":"user","kind":"info","body":"hi","about":[{"type":"topic","id":"x","project":"other"}]}`},
		{"too many refs", "send", fmt.Sprintf(`{"to":"user","kind":"info","body":"hi","refs":%s}`, refs)},
		{"duplicate refs", "send", `{"to":"user","kind":"info","body":"hi","refs":["a","a"]}`},
		{"too much body", "send", fmt.Sprintf(`{"to":"user","kind":"info","body":%q}`, strings.Repeat("中", 20001))},
		{"trailing object", "reply", `{"ref":"m","body":"true"}{}`},
		{"trailing null", "reply", `{"ref":"m","body":"true"} null`},
		{"duplicate key", "reply", `{"ref":"m","ref":"x","body":"true"}`},
		{"duplicate escaped key", "reply", `{"ref":"m","r\u0065f":"x","body":"true"}`},
		{"wrong case", "reply", `{"Ref":"m","body":"true"}`},
		{"null field", "reply", `{"ref":null,"body":"true"}`},
		{"not an object", "stay_silent", `[]`},
		{"null tool object", "stay_silent", `null`},
		{"not enough options", "ask", ask("选哪个？", `["a"]`, "close")},
		{"too many options", "ask", ask("选哪个？", `["a","b","c","d","e"]`, "close")},
		{"duplicate options", "ask", ask("选哪个？", `["a","a"]`, "close")},
		{"too long option", "ask", ask("选哪个？", fmt.Sprintf(`[%q,"b"]`, strings.Repeat("中", 41)), "close")},
		{"too long question", "ask", ask(strings.Repeat("中", 501), `["a","b"]`, "close")},
		{"expiry cannot execute", "ask", ask("选哪个？", `["a","b"]`, "run")},
		{"expired deadline", "ask", fmt.Sprintf(`{"to":"user","question":"Q","deadline":%d,"wait":false,"on_expire":"close"}`, testNow.UnixMilli())},
		{"fractional deadline", "ask", `{"to":"user","question":"Q","deadline":1950000000000.1,"wait":false,"on_expire":"close"}`},
		{"missing wait", "ask", fmt.Sprintf(`{"to":"user","question":"Q","deadline":%d,"on_expire":"close"}`, future)},
		{"handoff does not accept new body", "handoff", `{"message_id":"m","to":"bot:lead","body":"mine"}`},
		{"handoff does not accept new attachments", "handoff", `{"message_id":"m","to":"bot:lead","attachment_ids":["mine"]}`},
		{"bare thread ID", "thread_read", `{"thread":"t","message_id":"m"}`},
		{"window includes anchor", "thread_read", `{"message_id":"m","before":10,"after":10}`},
		{"negative window", "thread_read", `{"message_id":"m","before":-1}`},
		{"cross-thread search", "thread_search", `{"query":"hi","scope":"all"}`},
		{"too many search results", "thread_search", `{"query":"hi","limit":11}`},
		{"invalid UTF-8", "stay_silent", "{\"reason\":\"\xff\"}"},
		{"scope guesses project", "steer", `{"delegation_id":"d","body":"b","scope":{"project_id":"p","objects":[{"type":"project","id":"p"}],"operations":["execute"]}}`},
		{"scope guesses operation", "steer", `{"delegation_id":"d","body":"b","scope":{"objects":[{"type":"project","id":"p"}],"operations":["merge"]}}`},
		{"scope guesses external path", "steer", `{"delegation_id":"d","body":"b","scope":{"objects":[{"type":"project","id":"p"}],"operations":["execute"],"paths":["../private"]}}`},
		{"scope guesses windows path", "steer", `{"delegation_id":"d","body":"b","scope":{"objects":[{"type":"project","id":"p"}],"operations":["execute"],"paths":["C:/private"]}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := ParseTool(RoleSupervisor, ModeChat, tt.tool, json.RawMessage(tt.json), testNow); got != nil || !errors.Is(err, ErrInvalid) {
				t.Fatalf("got %#v, %v; want invalid", got, err)
			}
		})
	}
}

func TestDelegateArmsAreExclusive(t *testing.T) {
	future := testNow.Add(time.Minute).UnixMilli()
	supervisor := fmt.Sprintf(`{"to":"bot:lead","authorization_id":"g","quote_id":"m","brief":"b","scope":%s,"deadline":%d}`, schemaScopeFixture, future)
	lead := fmt.Sprintf(`{"helper":"lite","authorization_id":"g","brief":"b","scope":%s,"deadline":%d,"title":"t","acceptance":"a"}`, schemaScopeFixture, future)
	for _, tt := range []struct {
		role Role
		args string
	}{
		{RoleLead, supervisor},
		{RoleLead, strings.TrimSuffix(lead, "}") + `,"to":"bot:lead"}`},
		{RoleLead, strings.TrimSuffix(lead, "}") + `,"kind":"ops"}`},
		{RoleLead, strings.TrimSuffix(lead, "}") + `,"machine":"workstation"}`},
		{RoleLead, strings.TrimSuffix(lead, "}") + `,"policy":{"auto_merge":true}}`},
		{RoleSupervisor, lead},
		{RoleSupervisor, strings.TrimSuffix(supervisor, "}") + `,"helper":"lite"}`},
		{RoleSupervisor, strings.Replace(supervisor, `"quote_id":"m",`, "", 1)},
	} {
		if got, err := ParseTool(tt.role, ModeChat, "delegate", json.RawMessage(tt.args), testNow); got != nil || !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s parsed %s: %#v, %v", tt.role, tt.args, got, err)
		}
	}
}

func TestToolSchemaAndHardAllowlist(t *testing.T) {
	for _, role := range []Role{RoleSupervisor, RoleLead} {
		specs := ToolSpecs(role, ModeChat)
		wantCount := 14
		if role == RoleSupervisor {
			wantCount = 13
		}
		if len(specs) != wantCount {
			t.Fatalf("%s: got %d specs, want %d", role, len(specs), wantCount)
		}
		for _, spec := range specs {
			var s struct {
				Type       string                     `json:"type"`
				Properties map[string]json.RawMessage `json:"properties"`
				Required   []string                   `json:"required"`
				Additional *bool                      `json:"additionalProperties"`
			}
			if err := json.Unmarshal(spec.Schema, &s); err != nil || s.Type != "object" || s.Additional == nil || *s.Additional || !ToolAllowed(role, ModeChat, spec.Name) {
				t.Fatalf("bad schema for %s/%s: %s (%v)", role, spec.Name, spec.Schema, err)
			}
			if s.Properties["sender"] != nil || s.Properties["authority"] != nil {
				t.Fatal("schema advertises control of provenance")
			}
			if spec.Name == "delegate" {
				switch role {
				case RoleSupervisor:
					if !slices.Contains(s.Required, "quote_id") || s.Properties["helper"] != nil {
						t.Fatalf("unexpected supervisor delegate: %s", spec.Schema)
					}
				case RoleLead:
					if !slices.Contains(s.Required, "helper") || s.Properties["to"] != nil {
						t.Fatalf("unexpected lead delegate: %s", spec.Schema)
					}
				}
			}
		}
		for _, name := range []string{"task_execute", "merge", "git_merge", "plan_approve", "mcp__repo__edit", "schedule_create", "web_search", "notify", "ask_supervisor"} {
			if ToolAllowed(role, ModeChat, name) || ToolAllowed(role, ModeTriage, name) {
				t.Fatalf("legacy / unknown %s tool escaped P2 allowlist: %s", role, name)
			}
		}
		names := P2ToolNames(role, ModeTriage)
		if !slices.Equal(names, []string{"inbox_list", "signal_triage", "stay_silent"}) || ToolAllowed(role, ModeChat, "signal_triage") {
			t.Fatalf("triage tool leakage for %s: %v", role, names)
		}
	}
	for _, name := range []string{"handoff", "steer", "stop"} {
		if _, err := ParseTool(RoleLead, ModeChat, name, json.RawMessage(`{}`), testNow); !errors.Is(err, ErrDenied) {
			t.Fatalf("lead invoked %s: %v", name, err)
		}
	}
	if ToolAllowed(RoleSupervisor, ModeChat, "plan_start") || ToolAllowed(RoleSupervisor, ModeChat, "topic_update") ||
		ToolAllowed("agent", ModeChat, "delegate") || ToolAllowed(RoleLead, "unknown", "delegate") {
		t.Fatal("hard role or mode boundary bypassed")
	}
}

func TestP3AgentToolGateDoesNotChangeP2(t *testing.T) {
	want := []string{"steer", "stop", "order_delivery"}
	names := P3ToolNames()
	if !slices.Equal(names, want) {
		t.Fatalf("unexpected P3 tools: %v", names)
	}
	names[0] = "handoff"
	if !slices.Equal(P3ToolNames(), want) {
		t.Fatal("caller mutated the capability set")
	}
	for _, name := range P3ToolNames() {
		if slices.Contains(P2ToolNames(RoleLead, ModeChat), name) || ToolAllowed(RoleLead, ModeChat, name) ||
			ToolAllowed(RoleSupervisor, ModeChat, name) != (name != "order_delivery") {
			t.Fatalf("P2 role boundary changed for %q", name)
		}
	}
	profile := AgentToolProfile{HelperID: "codex", Version: "unverified", Source: "sous"}
	verified := func(p AgentToolProfile) bool { return p == profile }
	for _, tt := range []struct {
		role    Role
		mode    TurnMode
		name    string
		enabled bool
		profile AgentToolProfile
		want    bool
	}{
		{RoleLead, ModeChat, "steer", true, profile, true},
		{RoleLead, ModeChat, "stop", true, profile, true},
		{RoleLead, ModeChat, "steer", false, profile, false},
		{RoleLead, ModeChat, "stop", true, AgentToolProfile{}, false},
		{RoleLead, ModeTriage, "stop", true, profile, false},
		{RoleSupervisor, ModeChat, "stop", true, profile, false},
		{RoleLead, ModeChat, "handoff", true, profile, false},
	} {
		if got := p3ToolAllowed(tt.role, tt.mode, tt.name, tt.enabled, tt.profile, verified); got != tt.want {
			t.Fatalf("gate for %+v: %v", tt, got)
		}
	}
	if P3ToolAllowed(RoleLead, ModeChat, "stop", true, profile) || len(P3ToolSpecs(RoleLead, ModeChat, true, profile)) != 0 {
		t.Fatal("an unverified profile exposed lead controls")
	}
	if _, err := ParseP3Tool(RoleLead, ModeChat, "stop", json.RawMessage(`{"delegation_id":"d","reason":"stop"}`), testNow, true, profile); !errors.Is(err, ErrDenied) {
		t.Fatalf("unverified profile dispatched: %v", err)
	}
}

func TestRouterP3ToolProfileLookup(t *testing.T) {
	helper, ok := guestwork.AgentByID("codex")
	if !ok {
		t.Fatal("missing catalog helper")
	}
	profile := AgentToolProfile{HelperID: helper.ID, Version: helper.Version, Source: guestwork.SourceSous}
	caps := guestwork.SessionCapabilities{MCP: true, MultiTurn: true, Cancel: true, AcceptResponse: true, FreshRecovery: true}
	exact := func(h, v, s string) (guestwork.SessionCapabilities, bool) {
		return caps, h == profile.HelperID && v == profile.Version && s == profile.Source
	}
	_, production := guestwork.SessionProfile(profile.HelperID, profile.Version, profile.Source)
	queue := ToolSpec{Name: "order_delivery", Schema: json.RawMessage(`{"type":"object"}`)}
	for _, tt := range []struct {
		name    string
		lookup  func(string, string, string) (guestwork.SessionCapabilities, bool)
		profile AgentToolProfile
		want    bool
	}{
		{"nil uses production", nil, profile, production},
		{"exact match", exact, profile, true},
		{"different helper", exact, AgentToolProfile{"claude", profile.Version, profile.Source}, false},
		{"different version", exact, AgentToolProfile{profile.HelperID, "fixture-v1", profile.Source}, false},
		{"different source", exact, AgentToolProfile{profile.HelperID, profile.Version, guestwork.SourceAccount}, false},
		{"miss does not fall back", func(string, string, string) (guestwork.SessionCapabilities, bool) {
			return caps, false
		}, profile, false},
		{"incomplete capability match", func(string, string, string) (guestwork.SessionCapabilities, bool) {
			return guestwork.SessionCapabilities{MCP: true}, true
		}, profile, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &Router{Agents: &AgentMessaging{ToolProfiles: tt.lookup}}
			want := []string{queue.Name}
			if tt.want {
				want = []string{"steer", "stop", queue.Name}
			}
			var names []string
			for _, spec := range r.P3ToolSpecs(RoleLead, ModeChat, true, tt.profile, queue) {
				names = append(names, spec.Name)
			}
			if !slices.Equal(names, want) {
				t.Fatalf("published %v, want %v", names, want)
			}
		})
	}
}

func TestP3OrderDeliveryGateAndPublication(t *testing.T) {
	spec := ToolSpec{Name: "order_delivery", Description: "order", Schema: json.RawMessage(`{"type":"object"}`)}
	profile := AgentToolProfile{} // No installed helper is required.
	for _, tt := range []struct {
		name    string
		role    Role
		mode    TurnMode
		enabled bool
		want    bool
	}{
		{"lead chat with P3 enabled", RoleLead, ModeChat, true, true},
		{"P3 disabled", RoleLead, ModeChat, false, false},
		{"lead triage", RoleLead, ModeTriage, true, false},
		{"supervisor chat", RoleSupervisor, ModeChat, true, false},
		{"agent chat", "agent", ModeChat, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := P3ToolAllowed(tt.role, tt.mode, spec.Name, tt.enabled, profile); got != tt.want {
				t.Fatalf("order_delivery allowed: %v, want %v", got, tt.want)
			}
			got := P3ToolSpecs(tt.role, tt.mode, tt.enabled, profile, spec, spec)
			if !tt.want {
				if len(got) != 0 {
					t.Fatalf("denied tool published: %+v", got)
				}
				return
			}
			if len(got) != 1 || got[0].Name != spec.Name || got[0].Description != spec.Description || !slices.Equal(got[0].Schema, spec.Schema) {
				t.Fatalf("canonical spec not published exactly once: %+v", got)
			}
		})
	}
	for _, input := range [][]ToolSpec{nil, {{Name: "order_delivery"}}, {{Name: "stop", Schema: spec.Schema}}} {
		if got := P3ToolSpecs(RoleLead, ModeChat, true, profile, input...); len(got) != 0 {
			t.Fatalf("published without the order_delivery spec: %+v", got)
		}
	}
	if _, err := ParseP3Tool(RoleLead, ModeChat, spec.Name, json.RawMessage(`{}`), testNow, true, profile); !errors.Is(err, ErrUnsupportedPhase) {
		t.Fatalf("order_delivery bypassed autowork's decoder: %v", err)
	}
}
