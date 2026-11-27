package supervisor

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// CodexDriver maps one Hub lease to one disposable Codex Guest. The factory
// receives only an isolation key, never a project path or provider credentials.
type CodexDriver struct {
	Guest func(conversationID string) botdriver.Guest
}

var _ TurnDriver = CodexDriver{}

func (d CodexDriver) available(role botchat.Role) bool {
	return d.Guest != nil && botdriver.Codex(string(role)).IsQualified()
}

func (d CodexDriver) RunTurn(ctx context.Context, in TurnInput, catalog ToolCatalog, executor ToolExecutor) TurnResult {
	if !d.available(in.Role) {
		return TurnResult{Err: botdriver.ErrNotQualified}
	}
	return d.run(ctx, in, catalog, executor, botdriver.Run)
}

func (d CodexDriver) run(ctx context.Context, in TurnInput, catalog ToolCatalog, executor ToolExecutor,
	run func(context.Context, botdriver.Guest, botdriver.Profile, botdriver.Turn, botdriver.Services) error) TurnResult {
	if d.Guest == nil {
		return TurnResult{Err: botdriver.ErrTransport}
	}
	inbox, err := json.Marshal(struct {
		Items      []store.InboxItem          `json:"items"`
		References map[string]InboxReferences `json:"references,omitempty"`
	}{in.Inbox, in.References})
	if err != nil {
		return TurnResult{Err: err}
	}
	environment, err := json.Marshal(in.Environment)
	if err != nil {
		return TurnResult{Err: err}
	}
	checkpoint, err := json.Marshal(struct {
		Position TurnCheckpoint    `json:"position"`
		Summary  string            `json:"segment_summary,omitempty"`
		History  []store.InboxItem `json:"history,omitempty"`
	}{in.Checkpoint, in.SegmentSummary, in.History})
	if err != nil {
		return TurnResult{Err: err}
	}
	// MCP breaks one model result into individual calls. Keep the Hub-only
	// signal needed to recognize a solitary stay_silent, not Guest testimony.
	var mu sync.Mutex
	var standaloneSilent bool
	refused := make(map[string]struct{})
	services := botdriver.Services{
		Catalog: catalog.Specs(),
		Model: func(ctx context.Context, req botdriver.ModelRequest) botdriver.ModelReply {
			mu.Lock()
			defer mu.Unlock()
			out := executor.ProxyModel(ctx, req.Path, req.Body)
			if req.Path == "/v1/responses" {
				standaloneSilent = out.OnlyToolWithoutText == silentSpec.Name
			}
			return botdriver.ModelReply{Status: out.Status, ContentType: out.ContentType, Body: out.Body}
		},
		Tool: func(ctx context.Context, req botdriver.ToolRequest) (botdriver.ToolReply, error) {
			mu.Lock()
			defer mu.Unlock()
			hasText := req.Name == silentSpec.Name && !standaloneSilent
			standaloneSilent = false
			// Replaying a ledger step after recovery can return the same refusal.
			// Within this Guest run, don't send it to the Hub a second time, even
			// if the model rewrites the JSON without changing its arguments.
			key := req.Name + "\x00" + botArgsHash(req.Args)
			if _, retry := refused[key]; retry {
				return botdriver.ToolReply{Content: "same tool call was already refused; change the arguments or stop", IsError: true}, nil
			}
			out, err := executor.Execute(ctx, TurnToolBatch{
				Calls:   []provider.ToolCall{{Name: req.Name, Args: req.Args}},
				HasText: hasText,
			})
			if err != nil {
				return botdriver.ToolReply{}, err
			}
			if len(out) != 1 {
				return botdriver.ToolReply{}, botdriver.ErrPrompt
			}
			if out[0].IsError {
				refused[key] = struct{}{}
			}
			return botdriver.ToolReply{Content: out[0].Content, IsError: out[0].IsError}, nil
		},
	}
	turn := botdriver.Turn{
		Instructions: "Use only the tools in the scoped catalog. Your Hub turn mode is " + string(in.Mode) + ".",
		Inbox:        inbox,
		Environment:  environment,
		Checkpoint:   checkpoint,
	}
	return TurnResult{Err: run(ctx, d.Guest(in.Checkpoint.ConversationID), botdriver.Codex(string(in.Role)), turn, services)}
}
