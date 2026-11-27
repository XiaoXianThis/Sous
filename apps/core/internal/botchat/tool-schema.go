package botchat

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxIDRunes   = 128
	maxBodyRunes = 20000
	maxRefs      = 16
	maxObjects   = 32
	maxPaths     = 32
	maxPathRunes = 1024
	maxWindow    = 20
	maxSearch    = 10
	maxToolBytes = 4 << 20
	maxUnixMilli = 253402300799999 // 9999-12-31T23:59:59.999Z
)

const ToolMergeStatus = "merge_status"

type TurnMode string

const (
	ModeChat   TurnMode = "chat"
	ModeTriage TurnMode = "triage"
)

var (
	commonTools = []string{
		"send", "ask", "reply", "delegate", "thread_read", "thread_search", "stay_silent",
		"current_time", "project_list", "topic_list", "topic_get", "plan_get",
		"memory_search", "memory_save", "memory_forget", "collaboration_subscribe", "collaboration_escalate", "collaboration_answer",
	}
	supervisorTools = []string{"steer", "stop", "handoff"}
	leadTools       = []string{
		"collaboration_open", "collaboration_send", "collaboration_read", "collaboration_close",
		"topic_create", "topic_update", "topic_link", "topic_merge", "topic_close", "topic_post",
		"plan_draft", "plan_revise", "plan_submit", "plan_start", ToolMergeStatus,
	}
	triageTools = []string{"inbox_list", "signal_triage", "stay_silent"}
)

// ToolAllowed is the hard P2 allowlist, including retained tools. Use it at
// invocation as well as publication. Unknown names never reach an old registry.
func ToolAllowed(role Role, mode TurnMode, name string) bool {
	if role != RoleSupervisor && role != RoleLead {
		return false
	}
	switch mode {
	case ModeTriage:
		return slices.Contains(triageTools, name)
	case ModeChat:
		return slices.Contains(commonTools, name) || role == RoleSupervisor && slices.Contains(supervisorTools, name) ||
			role == RoleLead && slices.Contains(leadTools, name)
	}
	return false
}

func P2ToolNames(role Role, mode TurnMode) []string {
	if role != RoleSupervisor && role != RoleLead {
		return nil
	}
	switch mode {
	case ModeTriage:
		return slices.Clone(triageTools)
	case ModeChat:
		if role == RoleSupervisor {
			return append(slices.Clone(commonTools), supervisorTools...)
		}
		return append(slices.Clone(commonTools), leadTools...)
	}
	return nil
}

type SendArgs struct {
	To     string      `json:"to"`
	Kind   MessageKind `json:"kind"`
	Body   string      `json:"body"`
	Refs   []string    `json:"refs,omitempty"`
	About  []ObjectRef `json:"about,omitempty"`
	Urgent bool        `json:"urgent,omitempty"`
}

type AskArgs struct {
	To       string   `json:"to"`
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
	Refs     []string `json:"refs,omitempty"`
	Urgent   bool     `json:"urgent,omitempty"`
	Deadline int64    `json:"deadline"`
	Wait     bool     `json:"wait"`
	OnExpire string   `json:"on_expire"`
}

type ReplyArgs struct {
	Ref  string `json:"ref"`
	Body string `json:"body"`
}

type DelegateArgs struct {
	AuthorizationID string   `json:"authorization_id"`
	QuoteID         string   `json:"quote_id,omitempty"`
	Brief           string   `json:"brief"`
	Scope           Scope    `json:"scope"`
	Deadline        int64    `json:"deadline"`
	To              string   `json:"to,omitempty"`
	Refs            []string `json:"refs,omitempty"`
	Urgent          bool     `json:"urgent,omitempty"`
	Helper          string   `json:"helper,omitempty"`
	Title           string   `json:"title,omitempty"`
	Acceptance      string   `json:"acceptance,omitempty"`
	Kind            string   `json:"kind,omitempty"`
	Verify          string   `json:"verify,omitempty"`
	DependsOn       []string `json:"depends_on,omitempty"`
	ReviewTaskID    string   `json:"review_task_id,omitempty"`
	TopicID         string   `json:"topic_id,omitempty"`
	PlanID          string   `json:"plan_id,omitempty"`
}

type SteerArgs struct {
	DelegationID string   `json:"delegation_id,omitempty"`
	TaskID       string   `json:"task_id,omitempty"`
	Body         string   `json:"body"`
	Scope        *Scope   `json:"scope,omitempty"`
	Deadline     *int64   `json:"deadline,omitempty"`
	Refs         []string `json:"refs,omitempty"`
}

type StopArgs struct {
	DelegationID string `json:"delegation_id,omitempty"`
	TaskID       string `json:"task_id,omitempty"`
	Reason       string `json:"reason"`
}

type HandoffArgs struct {
	MessageID string `json:"message_id"`
	To        string `json:"to"`
	Note      string `json:"note,omitempty"`
}

type ThreadReadArgs struct {
	ConversationID string `json:"conversation_id,omitempty"`
	MessageID      string `json:"message_id"`
	Before         int    `json:"before"`
	After          int    `json:"after"`
}

type ThreadSearchArgs struct {
	ConversationID string `json:"conversation_id,omitempty"`
	Query          string `json:"query"`
	Limit          int    `json:"limit"`
}

type StaySilentArgs struct {
	Reason string `json:"reason,omitempty"`
}

// ToolSpec has no provider dependency. Convert it to the provider's spec at
// registration time, after intersecting with the current effective permissions.
type ToolSpec struct {
	Name, Description string
	Schema            json.RawMessage
}

type schema struct {
	Type                 string             `json:"type"`
	Description          string             `json:"description,omitempty"`
	Properties           map[string]*schema `json:"properties,omitempty"`
	Required             []string           `json:"required,omitempty"`
	AdditionalProperties *bool              `json:"additionalProperties,omitempty"`
	Items                *schema            `json:"items,omitempty"`
	Enum                 []string           `json:"enum,omitempty"`
	Pattern              string             `json:"pattern,omitempty"`
	MinLength            int                `json:"minLength,omitempty"`
	MaxLength            int                `json:"maxLength,omitempty"`
	MinItems             int                `json:"minItems,omitempty"`
	MaxItems             int                `json:"maxItems,omitempty"`
	UniqueItems          bool               `json:"uniqueItems,omitempty"`
	Minimum              *int64             `json:"minimum,omitempty"`
	Maximum              *int64             `json:"maximum,omitempty"`
	check                func(string) bool
}

func object(required []string, props map[string]*schema) *schema {
	closed := false
	return &schema{Type: "object", Properties: props, Required: required, AdditionalProperties: &closed}
}

func text(max int) *schema { return &schema{Type: "string", MinLength: 1, MaxLength: max} }

func enum[S ~string](values ...S) *schema {
	options := make([]string, len(values))
	for i, v := range values {
		options[i] = string(v)
	}
	return &schema{Type: "string", Enum: options}
}

func number(min, max int64) *schema { return &schema{Type: "integer", Minimum: &min, Maximum: &max} }

func array(item *schema, min, max int) *schema {
	return &schema{Type: "array", Items: item, MinItems: min, MaxItems: max, UniqueItems: true}
}

func destination(allowUser bool) *schema {
	s := text(4 + maxIDRunes)
	s.Pattern = `^bot:[^\s]+$`
	if allowUser {
		s.Pattern = `^(user|bot:[^\s]+)$`
	}
	s.check = func(v string) bool {
		id, bot := strings.CutPrefix(v, "bot:")
		return allowUser && v == "user" || bot && validID(id) && (allowUser || id != SupervisorID)
	}
	return s
}

type toolDefinition struct {
	description string
	schema      *schema
	leadSchema  *schema // optional schema for the lead role
	newArgs     func() any
}

func (d toolDefinition) forRole(r Role) *schema {
	if r == RoleLead && d.leadSchema != nil {
		return d.leadSchema
	}
	return d.schema
}

var toolDefinitions = newToolDefinitions()

func newToolDefinitions() map[string]toolDefinition {
	id := text(maxIDRunes)
	id.check = validID
	reviewTaskID := *id
	reviewTaskID.Description = "仅复审未合并成果且 kind 为 review 时填写原任务 ID；dev 或其他 kind 必须完全省略此字段，不填 null、空串或占位值。"
	body := text(maxBodyRunes)
	refs := array(id, 0, maxRefs)
	boolean := &schema{Type: "boolean"}
	deadline := number(1, maxUnixMilli)
	ref := func(types []ObjectType) *schema {
		return object([]string{"type", "id"}, map[string]*schema{"type": enum(types...), "id": id})
	}
	scope := object([]string{"objects", "operations"}, map[string]*schema{
		"objects":    array(ref(append(slices.Clone(aboutTypes), ObjectProject)), 1, maxObjects),
		"operations": array(enum(scopeOperations...), 1, len(scopeOperations)),
		"paths":      array(text(maxPathRunes), 0, maxPaths),
	})
	return map[string]toolDefinition{
		"collaboration_open":      {"与另一位负责人创建平级协作会话；只协调，不授权。", object([]string{"peer", "topic"}, map[string]*schema{"peer": destination(false), "topic": text(180)}), nil, func() any { return new(CollaborationOpenArgs) }},
		"collaboration_send":      {"发一条平级 tell 或 ask，均为资料。报告进度应写共享状态；interrupt 只用于请求叫停或缩小范围。", object([]string{"collaboration_id", "to", "intent", "body", "summary"}, map[string]*schema{"collaboration_id": id, "to": destination(false), "intent": enum("tell", "ask"), "priority": enum("interrupt", "normal", "low"), "body": body, "summary": text(160), "supersedes": id, "merge_key": id, "ttl_seconds": number(1, 86400)}), nil, func() any { return new(CollaborationSendArgs) }},
		"collaboration_read":      {"按引用读取自己参加的平级协作消息原文；始终是资料。", object([]string{"ref"}, map[string]*schema{"ref": id}), nil, func() any { return new(CollaborationReadArgs) }},
		"collaboration_close":     {"结束自己参加的协作会话；结束后只读。", object([]string{"collaboration_id"}, map[string]*schema{"collaboration_id": id}), nil, func() any { return new(CollaborationCloseArgs) }},
		"collaboration_subscribe": {"订阅有权查看的任务完成事件；由 Hub 唤醒，无须轮询。", object([]string{"task_id"}, map[string]*schema{"task_id": id}), nil, func() any { return new(CollaborationSubscribeArgs) }},

		"collaboration_escalate": {"把当前由你持有、不能解决的问题上浮一级。", object([]string{"ref"}, map[string]*schema{"ref": id}), nil, func() any { return new(CollaborationEscalateArgs) }},
		"collaboration_answer":   {"答复当前由你持有的协作问题，Hub 送回原提问者。", object([]string{"ref", "body"}, map[string]*schema{"ref": id, "body": body}), nil, func() any { return new(CollaborationAnswerArgs) }},

		"send": {"给用户或有权限的直属上下级发送告知或汇报。", object([]string{"to", "kind", "body"}, map[string]*schema{
			"to": destination(true), "kind": enum(KindInfo, KindReport), "body": body, "refs": refs,
			"about": array(ref(aboutTypes), 0, maxObjects), "urgent": boolean,
		}), nil, func() any { return new(SendArgs) }},
		"ask": {"向用户提问；明确毫秒截止时间和到期处理。", object([]string{"to", "question", "deadline", "wait", "on_expire"}, map[string]*schema{
			"to": enum("user"), "question": text(500), "options": array(text(40), 2, 4), "refs": refs,
			"urgent": boolean, "deadline": deadline, "wait": boolean, "on_expire": enum("close", "remind_once"),
		}), nil, func() any { return new(AskArgs) }},
		"reply": {"答复实际收到的一条消息，由系统送给原发送者。", object([]string{"ref", "body"}, map[string]*schema{
			"ref": id, "body": body,
		}), nil, func() any { return new(ReplyArgs) }},
		"delegate": {"用现有授权委派工作；范围和截止时间不得超过授权。", object([]string{"to", "authorization_id", "quote_id", "brief", "scope", "deadline"}, map[string]*schema{
			"to": destination(false), "authorization_id": id, "quote_id": id, "brief": text(10000),
			"scope": scope, "deadline": deadline, "refs": refs, "urgent": boolean,
		}), object([]string{"helper", "authorization_id", "brief", "scope", "deadline", "title", "acceptance"}, map[string]*schema{
			"helper": id, "authorization_id": id, "quote_id": id, "brief": text(10000), "scope": scope, "deadline": deadline,
			"title": text(320), "acceptance": text(4000), "kind": enum("dev", "review", "research", "repro", "proto"),
			"verify": text(4000), "depends_on": refs, "review_task_id": &reviewTaskID, "topic_id": id, "plan_id": id,
		}), func() any { return new(DelegateArgs) }},
		"steer": {"向既有负责人委派追加说明；仅能缩小范围或提前期限。", object([]string{"delegation_id", "body"}, map[string]*schema{
			"delegation_id": id, "body": body, "scope": scope, "deadline": deadline, "refs": refs,
		}), object([]string{"body"}, map[string]*schema{
			"delegation_id": id, "task_id": id, "body": body, "scope": scope, "deadline": deadline, "refs": refs,
		}), func() any { return new(SteerArgs) }},
		"stop": {"撤销既有负责人委派，不撤回已产生的成果。", object([]string{"delegation_id", "reason"}, map[string]*schema{
			"delegation_id": id, "reason": text(500),
		}), object([]string{"reason"}, map[string]*schema{
			"delegation_id": id, "task_id": id, "reason": text(500),
		}), func() any { return new(StopArgs) }},
		"handoff": {"把认证用户的原消息逐字移交负责人；附言不属于用户原话。", object([]string{"message_id", "to"}, map[string]*schema{
			"message_id": id, "to": destination(false), "note": body,
		}), nil, func() any { return new(HandoffArgs) }},
		"thread_read": {"按消息 ID 读取可见原文，含锚点最多 20 条。", object([]string{"message_id"}, map[string]*schema{
			"conversation_id": id, "message_id": id, "before": number(0, maxWindow-1), "after": number(0, maxWindow-1),
		}), nil, func() any { return new(ThreadReadArgs) }},
		"thread_search": {"在可见会话中搜索消息，每次最多 10 条。", object([]string{"query"}, map[string]*schema{
			"conversation_id": id, "query": text(500), "limit": number(1, maxSearch),
		}), nil, func() any { return new(ThreadSearchArgs) }},
		"stay_silent": {"结束本轮，不发送回复。", object(nil, map[string]*schema{
			"reason": text(500),
		}), nil, func() any { return new(StaySilentArgs) }},
	}
}

// ToolSpecs lists only the new schemas; retained tools get their schemas from
// their existing definitions, filtered through ToolAllowed.
func ToolSpecs(role Role, mode TurnMode) []ToolSpec {
	var specs []ToolSpec
	for _, name := range P2ToolNames(role, mode) {
		if d, ok := toolDefinitions[name]; ok {
			specs = append(specs, d.spec(role, name))
		}
	}
	return specs
}

func (d toolDefinition) spec(role Role, name string) ToolSpec {
	raw, err := json.Marshal(d.forRole(role))
	if err != nil {
		panic(err) // static schema, no custom JSON encoding
	}
	description := d.description
	if role == RoleLead && name == "delegate" {
		description += " authorization_id 使用本轮列出的授权来源 ID；直接派给助手时省略 quote_id。helper 填工作机支持的助手 ID（如 codex，不是显示名称）；verify 只能填可在 Linux 隔离环境执行的 shell 命令；自然语言验收条件填 acceptance。仅复审未合并成果时，kind 填 review，review_task_id 填原任务 ID；不要用普通 depends_on 代替待审成果绑定。dev 等非 review 委派必须完全省略 review_task_id，不填 null、空串或占位值。不确定命令时省略 verify，lite 除外。scope.objects 须含当前项目（type 为 project，id 为项目 ID），scope.operations 填 [\"execute\"]，不要自行添加委派或合并权限。deadline 必须是未来的 Unix 毫秒整数（不是秒）；可选字段不用就省略，不填 null。"
	}
	return ToolSpec{Name: name, Description: description, Schema: raw}
}

// ParseTool returns a pointer to the corresponding Args type. This checks only
// syntax and bounds: adapters must separately resolve recipients, references,
// per-turn limits, live authorization and other operation-specific constraints.
func ParseTool(role Role, mode TurnMode, name string, raw json.RawMessage, now time.Time) (any, error) {
	if !ToolAllowed(role, mode, name) {
		return nil, ErrDenied
	}
	return parseToolArgs(role, name, raw, now)
}

func parseToolArgs(role Role, name string, raw json.RawMessage, now time.Time) (any, error) {
	d, ok := toolDefinitions[name]
	if !ok {
		return nil, ErrDenied
	}
	if err := d.forRole(role).validate(raw); err != nil {
		return nil, err
	}
	a := d.newArgs()
	if v, ok := a.(*ThreadReadArgs); ok {
		v.Before, v.After = 3, 3
	}
	if v, ok := a.(*ThreadSearchArgs); ok {
		v.Limit = maxSearch
	}
	if err := json.Unmarshal(raw, a); err != nil {
		return nil, ErrInvalid
	}
	future := func(ms int64) bool { return !now.IsZero() && time.UnixMilli(ms).After(now) }
	switch v := a.(type) {
	case *AskArgs:
		if !future(v.Deadline) || !unique(v.Options) || !unique(v.Refs) {
			return nil, ErrInvalid
		}
	case *SendArgs:
		if !unique(v.About) || !unique(v.Refs) {
			return nil, ErrInvalid
		}
	case *DelegateArgs:
		switch {
		case !future(v.Deadline):
			return nil, &ArgumentError{"/deadline", "future_deadline", "Use a future Unix timestamp in whole milliseconds, not seconds; check current_time if needed."}
		case !unique(v.Refs):
			return nil, &ArgumentError{"/refs", "uniqueItems", "Array items must be unique; remove duplicates."}
		case !unique(v.DependsOn):
			return nil, &ArgumentError{"/depends_on", "uniqueItems", "Array items must be unique; remove duplicates."}
		case !unique(v.Scope.Objects):
			return nil, &ArgumentError{"/scope/objects", "uniqueItems", "Array items must be unique; remove duplicates."}
		case !unique(v.Scope.Operations):
			return nil, &ArgumentError{"/scope/operations", "uniqueItems", "Array items must be unique; remove duplicates."}
		case !unique(v.Scope.Paths):
			return nil, &ArgumentError{"/scope/paths", "uniqueItems", "Array items must be unique; remove duplicates."}
		case !scopeShape(v.Scope):
			return nil, &ArgumentError{"/scope", "scope_shape", "Use declared objects and operations and clean project-relative paths."}
		case v.ReviewTaskID != "" && v.Kind != "review":
			return nil, &ArgumentError{"/review_task_id", "review_kind", "Omit this field unless kind is review."}
		}
		// AutoWork checks UTF-8 bytes in addition to the schema's rune limits.
		if v.Helper != "" {
			switch {
			case len(v.Title) > 320:
				return nil, &ArgumentError{"/title", "max_bytes", "Use at most 320 UTF-8 bytes."}
			case len(v.Brief) > 10000:
				return nil, &ArgumentError{"/brief", "max_bytes", "Use at most 10000 UTF-8 bytes."}
			case len(v.Acceptance) > 4000:
				return nil, &ArgumentError{"/acceptance", "max_bytes", "Use at most 4000 UTF-8 bytes."}
			}
		}
	case *StopArgs:
		if (v.TaskID == "") == (v.DelegationID == "") {
			return nil, ErrInvalid
		}
	case *SteerArgs:
		if (v.TaskID == "") == (v.DelegationID == "") || v.Deadline != nil && !future(*v.Deadline) || v.Scope != nil && !scopeShape(*v.Scope) || !unique(v.Refs) {
			return nil, ErrInvalid
		}
	case *ThreadReadArgs:
		if v.Before+v.After+1 > maxWindow {
			return nil, ErrInvalid
		}
	}
	return a, nil
}

// ValidateRetainedArgs applies the closed-object P2 parser to the internal
// schemas of retained tools. Their business validators still set domain limits.
func ValidateRetainedArgs(spec, raw json.RawMessage) error {
	var s schema
	if err := json.Unmarshal(spec, &s); err != nil || s.Type != "object" {
		return ErrInvalid
	}
	return s.validate(raw)
}

// ArgumentError identifies a check without retaining an argument value or an
// undeclared property name. The empty pointer identifies the root object.
type ArgumentError struct {
	Pointer, Rule, Expectation string
}

func (*ArgumentError) Error() string { return ErrInvalid.Error() }
func (*ArgumentError) Unwrap() error { return ErrInvalid }

func (s *schema) validate(raw json.RawMessage) error {
	if len(raw) > maxToolBytes || !utf8.Valid(raw) {
		return ErrInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if issue := s.accept(dec, ""); issue != nil {
		return issue
	}
	if _, err := dec.Token(); err != io.EOF {
		return ErrInvalid
	}
	return nil
}

func schemaPointer(parent, field string) string {
	if len(parent)+1+len(field) > 128 {
		return parent
	}
	for _, c := range field {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return parent
		}
	}
	return parent + "/" + field
}

// accept uses the same definitions as the emitted schema. Token parsing keeps
// exact field names and detects duplicates before Go's struct decoder can
// collapse them or accept case-insensitive field matches.
func (s *schema) accept(d *json.Decoder, pointer string) *ArgumentError {
	token, err := d.Token()
	if err != nil {
		return &ArgumentError{pointer, "json", "Send valid JSON."}
	}
	switch s.Type {
	case "object":
		if token != json.Delim('{') {
			return &ArgumentError{pointer, "type", "Use a JSON object, or omit it if optional."}
		}
		seen := make(map[string]bool, len(s.Properties))
		for d.More() {
			field, err := d.Token()
			key, ok := field.(string)
			child := s.Properties[key]
			if err != nil || !ok || child == nil {
				return &ArgumentError{pointer, "properties", "Use only the declared field names."}
			}
			p := schemaPointer(pointer, key)
			if seen[key] {
				return &ArgumentError{p, "duplicate_key", "Include this field only once."}
			}
			if issue := child.accept(d, p); issue != nil {
				return issue
			}
			seen[key] = true
		}
		for _, key := range s.Required {
			if !seen[key] {
				return &ArgumentError{schemaPointer(pointer, key), "required", "Include this required field."}
			}
		}
		if end, err := d.Token(); err == nil && end == json.Delim('}') {
			return nil
		}
	case "array":
		if token != json.Delim('[') || s.Items == nil {
			return &ArgumentError{pointer, "type", "Use a JSON array, or omit it if optional."}
		}
		limit := s.MaxItems
		if limit == 0 {
			limit = 100 // retained lists have their own, usually smaller domain limits
		}
		var count int
		for d.More() {
			if count >= limit {
				return &ArgumentError{pointer, "maxItems", "Stay within the declared array size limit."}
			}
			if issue := s.Items.accept(d, schemaPointer(pointer, strconv.Itoa(count))); issue != nil {
				return issue
			}
			count++
		}
		if end, err := d.Token(); err == nil && end == json.Delim(']') {
			if count < s.MinItems {
				return &ArgumentError{pointer, "minItems", "Include the minimum number of items declared by the schema."}
			}
			return nil
		}
	case "string":
		v, ok := token.(string)
		if !ok {
			return &ArgumentError{pointer, "type", "Use a JSON string, or omit it if optional."}
		}
		if len(s.Enum) > 0 {
			if slices.Contains(s.Enum, v) {
				return nil
			}
			return &ArgumentError{pointer, "enum", "Use one of the declared choices."}
		}
		limit := s.MaxLength
		if limit == 0 {
			limit = maxBodyRunes
		}
		if utf8.RuneCountInString(v) <= limit && !strings.ContainsRune(v, 0) &&
			(s.MinLength == 0 || validText(v, limit)) && (s.check == nil || s.check(v)) {
			return nil
		}
		return &ArgumentError{pointer, "string", "Match the declared format and length limits."}
	case "integer":
		if v, ok := token.(json.Number); ok {
			if i, err := v.Int64(); err == nil && (s.Minimum == nil || i >= *s.Minimum) && (s.Maximum == nil || i <= *s.Maximum) {
				return nil
			}
		}
		if pointer == "/deadline" {
			return &ArgumentError{pointer, "integer", "Use a future Unix timestamp in whole milliseconds, without a decimal point or exponent."}
		}
		return &ArgumentError{pointer, "integer", "Use a whole JSON integer in the declared range, without a decimal point or exponent."}
	case "boolean":
		if _, ok := token.(bool); ok {
			return nil
		}
		return &ArgumentError{pointer, "type", "Use a JSON boolean, or omit it if optional."}
	}
	return &ArgumentError{pointer, "json", "Match the declared JSON argument schema."}
}
