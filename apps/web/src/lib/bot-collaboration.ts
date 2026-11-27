import type { Bot, BotCollaboration, BotCollaborationDetail, BotCollaborationMessage, BotCollaborationQuestion, BotQuestionLayer } from './bot-api'

export const collaborationEnded = (item: BotCollaboration) => item.read_only || item.ended_at != null || !!item.legacy_thread_id

export function collaborationPeerId(item: BotCollaboration, owner: string, bots: Record<string, Bot>) {
  return item.participants.find((id) => id !== owner && (!item.legacy_thread_id || isCurrentLead(id, bots)))
}

export function isCurrentLead(id: string, bots: Record<string, Bot>) {
  return bots[id]?.kind === 'lead' && !bots[id].archived_at
}

export function collaborationStopReason(reason?: string) {
  switch (reason) {
    case 'closed': return '已完成'
    case 'pair_turn_limit': return '已到 12 轮上限'
    case 'no_progress': return '连续 3 轮没有进展，已停止并通知上级'
    case 'hourly_limit': return '本小时自动轮数已用完'
    case 'user_stopped': return '已叫停'
    default: return '已结束'
  }
}

export function collaborationMessageState(state: string) {
  return state === 'superseded' ? '已被更新' : state === 'expired' ? '已过期' : undefined
}

export const collaborationQuestionLevel: Record<BotQuestionLayer, string> = { lead: '负责人', supervisor: '主管', user: '你', subagent: '子 agent' }

export function collaborationQuestionTime(question: BotCollaborationQuestion, now: number) {
  if (question.status !== 'open' || question.holder_layer === 'user') return undefined
  const level = `在${collaborationQuestionLevel[question.holder_layer]}`
  if (question.deadline == null) return { text: level, warning: false }
  const ms = Math.max(0, question.deadline - now)
  return { text: `${level} · 剩 ${Math.ceil(ms / 60_000)} 分钟`, warning: ms < 120_000 }
}

interface Positioned { at: number; seq: number }
export const compareCollaborationPosition = (a: Positioned, b: Positioned) => a.at - b.at || a.seq - b.seq

/** Only adjacent exchanges in the rendered supervisor timeline are collapsed. */
export function collaborationSummaryGroups(details: BotCollaborationDetail[], separators: Positioned[]) {
  type Summary = Pick<BotCollaborationMessage, 'id' | 'seq' | 'collaboration_id' | 'sender' | 'recipient' | 'summary'> & Positioned
  const rows: (Positioned & { summaryRow?: Summary })[] = [
    ...separators,
    ...details.flatMap(({ messages }) => messages.flatMap(({ id, seq, collaboration_id, sender, recipient, summary, created_at: at }) =>
      summary.trim() ? [{ at, seq, summaryRow: { id, at, seq, collaboration_id, sender, recipient, summary } }] : [])),
  ].sort(compareCollaborationPosition)
  const groups: Summary[][] = []
  let previous: Summary[] | undefined
  for (const { summaryRow } of rows) {
    if (!summaryRow) { previous = undefined; continue }
    if (previous?.[0]?.collaboration_id === summaryRow.collaboration_id) previous.push(summaryRow)
    else { previous = [summaryRow]; groups.push(previous) }
  }
  return groups
}
