package localrun

const AgentQuotaProtocol = 1 // Host control socket; independent of Guest NDJSON.

type AgentQuotaBinding struct {
	TaskID             string `json:"task_id"`
	AgentID            string `json:"agent_id"`
	LeaseID            string `json:"lease_id"`
	RuntimeEpoch       int64  `json:"runtime_epoch"`
	SessionIncarnation int64  `json:"incarnation"`
}

type AgentQuotaReceipt struct {
	AgentQuotaBinding `json:"binding"`
	ID                string `json:"id"`
	Seq               int64  `json:"seq"`
}

type AgentQuotaRequest struct {
	Version     int                `json:"version"`
	Action      string             `json:"action"` // quiesce | continue
	Binding     *AgentQuotaBinding `json:"binding,omitempty"`
	Receipt     *AgentQuotaReceipt `json:"receipt,omitempty"`
	NextLeaseID string             `json:"next_lease_id,omitempty"`
}

type AgentQuotaReply struct {
	Version int                `json:"version"`
	Code    string             `json:"code,omitempty"`
	Receipt *AgentQuotaReceipt `json:"receipt,omitempty"`
}
