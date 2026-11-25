package botchat

import (
	"encoding/json"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// RequestedAutoMerge reads the owner's stored choice, not an effective grant.
// Missing, malformed and legacy values are off.
func RequestedAutoMerge(row store.Bot) bool {
	var config map[string]json.RawMessage
	return json.Unmarshal(row.Perms, &config) == nil && string(config["auto_merge"]) == "true"
}
