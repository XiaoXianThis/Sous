package store

// InboxItem is the Hub-owned input envelope. Model drivers never choose its
// references, actor, authority, delivery annotations or sequence watermark.
type InboxItem struct {
	ID              string `json:"id"`
	Seq             int64  `json:"seq"`
	Ref             string `json:"ref"`
	ConversationID  string `json:"conversation_id,omitempty"`
	CollaborationID string `json:"collaboration_id,omitempty"`
	Body            string `json:"body,omitempty"`
	ExpiresAt       int64  `json:"expires_at,omitempty"`
	Supersedes      string `json:"supersedes,omitempty"`
	MergeKey        string `json:"merge_key,omitempty"`
	Copy            bool   `json:"copy,omitempty"`
	Actor           string `json:"actor"`
	Authority       string `json:"authority"`
	Intent          string `json:"intent"`
	Priority        string `json:"priority"`
	Summary         string `json:"summary"`
}
