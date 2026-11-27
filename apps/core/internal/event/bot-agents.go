package event

import "strings"

const (
	BotAgentWorkMarked        Type = "bot.agent.work.marked"
	BotAgentCopyPut           Type = "bot.agent.copy.put"
	BotAgentCheckpoint        Type = "bot.agent.checkpoint"
	BotAgentPoolPut           Type = "bot.agent.pool.put"
	BotAgentThrottle          Type = "bot.agent.throttle"
	BotAgentLeaseAcquired     Type = "bot.agent.lease.acquired"
	BotAgentLeaseDraining     Type = "bot.agent.lease.draining"
	BotAgentLeaseReleased     Type = "bot.agent.lease.released"
	BotAgentSessionPut        Type = "bot.agent.session.put"
	BotAgentSessionLost       Type = "bot.agent.session.lost"
	BotAgentPromptBegun       Type = "bot.agent.prompt.begun"
	BotAgentPromptState       Type = "bot.agent.prompt.state"
	BotAgentProgress          Type = "bot.agent.progress"
	BotAgentDeliveryClaimed   Type = "bot.agent.delivery.claimed"
	BotAgentDeliverySeen      Type = "bot.agent.delivery.seen"
	BotAgentReplyReferenced   Type = "bot.agent.reply.referenced"
	BotAgentDeliveryEnded     Type = "bot.agent.delivery.ended"
	BotAgentMCPReleased       Type = "bot.agent.mcp.released"
	BotAgentInterruptPut      Type = "bot.agent.interrupt.put"
	BotAgentCallPut           Type = "bot.agent.call.put"
	BotAgentAskPut            Type = "bot.agent.ask.put"
	BotAgentResumeBegun       Type = "bot.agent.resume.begun"
	BotAgentResumeState       Type = "bot.agent.resume.state"
	BotAgentMergePut          Type = "bot.agent.merge.put"
	BotAgentPublishSeen       Type = "bot.agent.publish.seen"
	BotAgentWarningPut        Type = "bot.agent.warning.put"
	BotAgentSummaryPut        Type = "bot.agent.summary.put"
	BotAgentMergeOrder        Type = "bot.agent.merge.order"
	BotAgentManualMerge       Type = "bot.agent.merge.manual"
	BotAgentDeliveryAction    Type = "bot.agent.merge.owner_action"
	BotAgentMergeApproved     Type = "bot.agent.merge.approved"
	BotAgentMergeApprovalUsed Type = "bot.agent.merge.approval.used"
	BotAgentMergeNotified     Type = "bot.agent.merge.notified"
	BotQuotaChanged           Type = "bot.quota.changed"
	BotWorkWarningChanged     Type = "bot.work.warning.changed"
)

func (t Type) IsBotAgents() bool {
	return strings.HasPrefix(string(t), "bot.agent.") || t == BotQuotaChanged || t == BotWorkWarningChanged
}

type BotQuotaChangedPayload struct {
	PoolID string `json:"pool_id"`
	Reason string `json:"reason"`
}

type BotWorkWarningChangedPayload struct {
	BotID     string `json:"bot_id"`
	ProjectID string `json:"project_id"`
	WarningID string `json:"warning_id"`
	Revision  int64  `json:"revision"`
	Action    string `json:"action"`
}
