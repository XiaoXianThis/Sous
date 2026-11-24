// Pure helpers for the WeChat-like main chat (design §2, §6): what each
// detail level shows, folding long replies, message states and unread counts.
import type { Verbosity } from './prefs'
import type { Message } from './types'

const DRAFT_SEQ = Number.MAX_SAFE_INTEGER

/** The first non-empty line, without Markdown marks, for a notification or a folded line. */
export function firstText(s: string): string {
  const line = s.split('\n').find((l) => l.trim()) ?? ''
  return line.trim().replace(/^【[^】]*】/, '').replace(/^#+\s*|^[-*>]\s+/, '').replace(/\*\*|__|`/g, '').trim().slice(0, 140)
}

/** Whether a message has its own row at this detail level. Reports are task cards, never rows. */
export function shownAt(m: Message, level: Verbosity): boolean {
  if (m.kind === 'report') return false
  if (level === 'all') return true
  if (m.kind === 'trigger' || m.kind === 'inspector' || m.kind === 'silent') return false
  if (m.kind === 'step') return level === 'standard'
  if (m.kind === 'signal') return level === 'standard'
  return true
}

export const FOLD_LINES = 6

/**
 * A reply longer than six lines folds to its first paragraph. A head that is
 * itself long keeps three lines; an open code fence is cut before it.
 */
export function foldReply(text: string): { folded: boolean; head: string } {
  const lines = text.replace(/\s+$/, '').split('\n')
  if (lines.length <= FOLD_LINES) return { folded: false, head: text }
  let head = text.trim().split(/\n\s*\n/)[0]
  if (head.split('\n').length > FOLD_LINES) head = head.split('\n').slice(0, 3).join('\n')
  const fences = head.match(/^```/gm)?.length ?? 0
  if (fences % 2 === 1) head = head.slice(0, head.lastIndexOf('```')).trimEnd()
  if (!head.trim()) head = lines.slice(0, 3).join('\n')
  return { folded: true, head }
}

export type Delivery = 'sent' | 'read' | 'done'
export const deliveryText: Record<Delivery, string> = { sent: '已发送', read: '已读', done: '✓✓' }

/** 已发送 → 已读 (the lead took it into a turn) → ✓✓ (answered, or handled silently). */
export function delivery(m: Message, msgs: Message[]): Delivery {
  if (m.role !== 'user' || m.kind === 'trigger') return 'done'
  if (msgs.some((x) => x.role === 'assistant' && x.kind !== 'step' && !x.streaming && (x.reply_to ?? 0) >= m.seq)) return 'done'
  return m.seen ? 'read' : 'sent'
}

/** Assistant messages newer than `seenSeq` that count as unread. */
export function unreadCount(msgs: Message[], seenSeq: number): number {
  let n = 0
  for (const m of msgs) {
    if (m.role !== 'assistant' || m.streaming || m.seq === DRAFT_SEQ || m.seq <= seenSeq) continue
    if (m.kind && m.kind !== 'notice' && m.kind !== 'ask' && m.kind !== 'consult' && m.kind !== 'dm' && m.kind !== 'plan_review' && m.kind !== 'triage_summary') continue
    n++
  }
  return n
}

/** The newest stored seq of a thread's messages. */
export function newestSeq(msgs: Message[]): number {
  let s = 0
  for (const m of msgs) if (m.seq !== DRAFT_SEQ && m.seq > s) s = m.seq
  return s
}

/** The ask a later user message answered with, if any (context.reply_to). */
export function answerOf(ask: Message, msgs: Message[]): string | undefined {
  return msgs.find((m) => m.role === 'user' && m.context?.reply_to === ask.id)?.content
}

/** Where each reported task's card sits: the seq of its first report. */
export function reportedTasks(msgs: Message[]): Map<string, number> {
  const at = new Map<string, number>()
  for (const m of msgs) {
    if (m.kind !== 'report' || !m.task_id) continue
    if (!at.has(m.task_id) || m.seq < at.get(m.task_id)!) at.set(m.task_id, m.seq)
  }
  return at
}

/** The newest report text of a task (the card's fallback summary). */
export function latestReport(msgs: Message[], taskId: string): Message | undefined {
  let last: Message | undefined
  for (const m of msgs) if (m.kind === 'report' && m.task_id === taskId && (!last || m.seq > last.seq)) last = m
  return last
}
