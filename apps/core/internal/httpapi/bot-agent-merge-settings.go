package httpapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func (s *Server) canSetBotAutoMerge(ctx context.Context, row store.Bot) bool {
	// A persisted P3 marker alone is not an enforcement adapter. Hub only
	// supplies the merge port for the qualified local desktop assembly.
	return s.browserBotAgents(ctx) && s.BotPermissions != nil && s.BotAgents.Merge != nil &&
		row.Kind == string(botchat.RoleLead) && row.ProjectID != "" && row.ArchivedAt == 0
}

// The permission write is versioned and independent of the display profile.
// It affects future delegations, not a prior candidate's pinned authority.
func (s *Server) patchBotAutoMerge(w http.ResponseWriter, r *http.Request, id string, version int64, enabled bool) {
	ctx := r.Context()
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		row, err := w.Bot(id)
		if err != nil {
			return err
		}
		if row.ArchivedAt != 0 {
			return botchat.ErrArchived
		}
		if row.PermVersion != version {
			return botchat.ErrStaleVersion
		}
		if !s.canSetBotAutoMerge(ctx, row) {
			return botchat.ErrUnsupportedPhase
		}
		var config map[string]json.RawMessage
		if err := json.Unmarshal(row.Perms, &config); err != nil {
			return err
		}
		if config == nil {
			config = make(map[string]json.RawMessage)
		}
		value, _ := json.Marshal(enabled)
		if string(config["auto_merge"]) == string(value) {
			return nil
		}
		config["auto_merge"] = value
		data, err := json.Marshal(config)
		if err != nil {
			return err
		}
		_, err = w.Append(event.New(event.BotPut, event.ActorUser, "", event.BotPutPayload{
			BotID: id, Perms: data, ExpectedPermVersion: &version,
		}))
		return err
	})
	if err != nil {
		botError(w, err)
		return
	}
	s.getBotPermissions(w, r)
}
