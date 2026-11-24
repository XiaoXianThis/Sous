// Topics-and-plans cards in a conversation (§6.2): a triage summary, a
// plan waiting for the user (with 通过), and a topic or plan that finished.
import { useEffect, useState } from 'react'
import { chat } from '../lib/app'
import { openProjectAt } from '../lib/project-focus'
import { planStatusText, topicsApi, type PlanStatus } from '../lib/topics-plans'
import type { Message } from '../lib/types'
import Icon from './Icon'

export const TOPIC_CARD_KINDS = ['triage_summary', 'plan_review', 'plan_status', 'topic_done', 'signal'] as const

export function isTopicCard(kind: Message['kind']): boolean {
  return (TOPIC_CARD_KINDS as readonly string[]).includes(kind ?? '')
}

/** Whether a message is in the main conversation (approval there is "由你在主对话中确认"). */
function inMain(m: Message): boolean {
  return chat.state.threads.find((t) => t.id === m.thread_id)?.kind === 'main'
}

export function PlanReviewCard({ message, time }: { message: Message; time: string }) {
  const planId = message.source?.plan_id ?? ''
  const project = message.source?.project_id ?? ''
  const [status, setStatus] = useState<PlanStatus | ''>('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  useEffect(() => {
    let alive = true
    if (planId) topicsApi.plan(planId).then((v) => { if (alive) setStatus(v.plan.status) }).catch(() => {})
    return () => { alive = false }
  }, [planId])
  const approve = async () => {
    setBusy(true)
    setError('')
    try {
      const v = await topicsApi.approve(planId, inMain(message) ? 'main_chat' : 'plan_page')
      setStatus(v.plan.status)
    } catch (e) {
      setError((e as Error).message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <article className="card grid gap-2 grid-cols-[minmax(0,1fr)] px-4 py-3 border-l-[3px] border-accent" data-testid="message-plan_review">
      <header className="flex items-center gap-2 min-w-0">
        <Icon name="note" size={15} className="text-accent flex-none" />
        <span className="text-[13.5px] font-semibold min-w-0 overflow-hidden text-ellipsis whitespace-nowrap">{message.content}</span>
        <span className="flex-1"></span>
        <time className="text-[11.5px] text-faint tabular-nums flex-none">{time}</time>
      </header>
      <div className="flex items-center gap-2">
        {status === 'pending' ? (
          <button className="btn small" disabled={busy || !planId} onClick={() => void approve()}>通过</button>
        ) : status ? <span className="pill">{planStatusText[status]}</span> : null}
        {project && <button className="btn small ghost" onClick={() => openProjectAt(project, 'plans', { plan: planId })}>查看方案</button>}
      </div>
      {error && <p role="alert" className="m-0 text-[12.5px] tone-danger">{error}</p>}
    </article>
  )
}

const looks: Record<string, { icon: string; label: string }> = {
  triage_summary: { icon: 'inbox', label: '线索摘要' },
  plan_status: { icon: 'note', label: '方案' },
  topic_done: { icon: 'check', label: '已完成' },
  signal: { icon: 'inbox', label: '新线索' },
}

export function TopicNote({ message, time }: { message: Message; time: string }) {
  const look = looks[message.kind ?? ''] ?? looks.plan_status
  const src = message.source
  return (
    <article className="flex items-center gap-2 min-w-0 text-[13px] px-1" data-testid={`message-${message.kind}`}>
      <Icon name={look.icon} size={14} className="text-muted flex-none" />
      <span className="text-muted flex-none">{look.label}</span>
      <span className="min-w-0 overflow-hidden text-ellipsis whitespace-nowrap selectable">{message.content}</span>
      <span className="flex-1"></span>
      {src?.project_id && (src.topic_ref || src.plan_id) && (
        <button className="link accent text-[12.5px] flex-none" onClick={() => openProjectAt(src.project_id, src.plan_id ? 'plans' : 'topics', { topic: src.topic_ref, plan: src.plan_id })}>查看</button>
      )}
      <time className="text-[11.5px] text-faint tabular-nums flex-none">{time}</time>
    </article>
  )
}

export default function TopicCard({ message, time }: { message: Message; time: string }) {
  if (message.kind === 'plan_review') return <PlanReviewCard message={message} time={time} />
  return <TopicNote message={message} time={time} />
}
