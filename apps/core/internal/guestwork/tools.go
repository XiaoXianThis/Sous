package guestwork

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxGuestToolArgs   = 64 << 10
	MaxGuestToolResult = 256 << 10
	MaxGuestAskWait    = 20 * time.Minute
	maxToolRefs        = 16
	maxGuestInbox      = 50
)

// GuestCall contains no caller, target, authority, project or copy identity.
// Its authenticated parent transport must supply those independently.
type GuestCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"arguments"`
}

type GuestReportArgs struct {
	RequestID string   `json:"request_id"`
	Summary   string   `json:"summary"`
	Changed   string   `json:"changed,omitempty"`
	Verified  string   `json:"verified,omitempty"`
	Next      string   `json:"next,omitempty"`
	Refs      []string `json:"refs,omitempty"`
	ReplyToID string   `json:"reply_to_id,omitempty"`
}

type GuestAskArgs struct {
	RequestID string   `json:"request_id"`
	Question  string   `json:"question"`
	Options   []string `json:"options,omitempty"`
	Refs      []string `json:"refs,omitempty"`
	Wait      *bool    `json:"wait"`     // required even when false
	Deadline  int64    `json:"deadline"` // Unix milliseconds, capped by server
	OnExpire  string   `json:"on_expire"`
}

type GuestInboxArgs struct {
	RequestID string   `json:"request_id"`
	Limit     *int     `json:"limit,omitempty"`
	AckIDs    []string `json:"ack_ids,omitempty"`
}

func (c GuestCall) Validate() error { _, err := c.Parse(); return err }

func (c GuestCall) Parse() (any, error) {
	bad := errors.New("invalid Guest tool arguments")
	if len(c.Args) > MaxGuestToolArgs {
		return nil, bad
	}
	switch c.Name {
	case "report":
		var v GuestReportArgs
		if StrictObject(c.Args, &v) == nil && toolID(v.RequestID) && toolText(v.Summary, 2000) && allOptionalText(2000, v.Changed, v.Verified, v.Next) && toolIDs(v.Refs, maxToolRefs) && (v.ReplyToID == "" || toolID(v.ReplyToID)) {
			return v, nil
		}
	case "ask":
		var v GuestAskArgs
		if StrictObject(c.Args, &v) == nil && toolID(v.RequestID) && toolText(v.Question, 500) && toolIDs(v.Refs, maxToolRefs) && v.Wait != nil && v.Deadline > 0 && v.Deadline <= 253402300799999 && (v.OnExpire == "close" || v.OnExpire == "remind_once") && validToolOptions(v.Options) {
			return v, nil
		}
	case "inbox":
		var v GuestInboxArgs
		if StrictObject(c.Args, &v) == nil && toolID(v.RequestID) && (v.Limit == nil || (*v.Limit >= 1 && *v.Limit <= maxGuestInbox)) && toolIDs(v.AckIDs, maxGuestInbox) {
			return v, nil
		}
	}
	return nil, bad
}

func toolID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func toolIDs(ids []string, max int) bool {
	if len(ids) > max {
		return false
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !toolID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func toolText(s string, max int) bool {
	return strings.TrimSpace(s) != "" && !strings.ContainsRune(s, 0) && utf8.RuneCountInString(s) <= max
}

func allOptionalText(max int, fields ...string) bool {
	for _, s := range fields {
		if s != "" && !toolText(s, max) {
			return false
		}
	}
	return true
}

func validToolOptions(options []string) bool {
	if options == nil {
		return true
	}
	if len(options) < 2 || len(options) > 4 {
		return false
	}
	seen := map[string]bool{}
	for _, option := range options {
		v := strings.TrimSpace(option)
		if !toolText(option, 40) || seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

// GuestTools contains the three public MCP tool definitions; it does not grant
// any authority or replace the server-side validation in Parse.
func GuestTools() []map[string]any {
	type schema = map[string]any
	text := func(max int) schema { return schema{"type": "string", "minLength": 1, "maxLength": max} }
	array := func(item schema, min, max int) schema {
		return schema{"type": "array", "items": item, "minItems": min, "maxItems": max, "uniqueItems": true}
	}
	tool := func(name, description string, required []string, properties schema) schema {
		return schema{"name": name, "description": description, "inputSchema": schema{"type": "object", "required": required, "properties": properties, "additionalProperties": false}}
	}
	id := text(128)
	id["pattern"] = "^[A-Za-z0-9_-]+$"
	return []schema{
		tool("report", "报告进展或答复收到的消息；这不是验收或完成证明。", []string{"request_id", "summary"}, schema{
			"request_id": id, "summary": text(2000), "changed": text(2000), "verified": text(2000), "next": text(2000), "refs": array(id, 0, maxToolRefs), "reply_to_id": id,
		}),
		tool("ask", "向用户提问；用 Unix 毫秒填截止时间。若重试同一问题，请保留原 request_id。", []string{"request_id", "question", "wait", "deadline", "on_expire"}, schema{
			"request_id": id, "question": text(500), "options": array(text(40), 2, 4), "refs": array(id, 0, maxToolRefs), "wait": schema{"type": "boolean"}, "deadline": schema{"type": "integer", "minimum": 1, "maximum": int64(253402300799999)}, "on_expire": schema{"type": "string", "enum": []string{"close", "remind_once"}},
		}),
		tool("inbox", "查看捎带给你的消息；只能确认已收到的 ID。", []string{"request_id"}, schema{
			"request_id": id, "limit": schema{"type": "integer", "minimum": 1, "maximum": maxGuestInbox}, "ack_ids": array(id, 0, maxGuestInbox),
		}),
	}
}
