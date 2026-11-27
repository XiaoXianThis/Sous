import { useEffect, useLayoutEffect, useRef, useState, type ButtonHTMLAttributes, type ReactNode } from 'react'
import { useAnimate, useReducedMotion } from 'motion/react'
import { replyToAsk } from '../lib/app'
import { answerOf, delivery } from '../lib/chat-view'
import { AGENT_MARKS } from '../lib/agents'
import { elapsed, helperStateText } from '../lib/helper-tasks'
import type { TeamTask } from '../lib/bot-scene'
import type { Bot, BotReceipt } from '../lib/bot-api'
import { triggerView } from '../lib/trigger'
import type { Message } from '../lib/types'
import type { Plan } from '../lib/topics-plans'
import Icon from './Icon'
import Markdown from './Markdown'
import MessageView, { Attachments, Thinking } from './Message'

export function IconButton({ icon, label, className = '', ...props }: ButtonHTMLAttributes<HTMLButtonElement> & { icon: string; label: string }) {
  return <button type="button" className={`bc-icon-btn ${className}`} aria-label={label} data-tip={label} {...props}><Icon name={icon} size={16} /></button>
}

export function BotAvatar({ name, size = '', supervisor, running, waiting, avatar }: { name: string; size?: string; supervisor?: boolean; running?: boolean; waiting?: boolean; avatar?: Bot['avatar'] }) {
  return <span className={`bc-avatar bc-${size || 'message-size'} ${supervisor ? 'bc-supervisor' : ''} ${waiting ? 'bc-wait' : running ? 'bc-run' : ''}`}
    aria-hidden="true" data-tip={waiting ? '在等你' : running ? '有子 agent 在运行' : undefined}>
    {avatar?.kind === 'image' ? <img className="size-full rounded-full object-cover" src={`/api/v1/attachments/${encodeURIComponent(avatar.value)}`} alt="" />
      : avatar?.kind === 'initial' ? avatar.value : supervisor ? 'S' : Array.from(name.trim())[0] ?? '?'}
    {supervisor && <span className="bc-star"><Icon name="star" size={12} /></span>}
  </span>
}

export function HelperAvatar({ name }: { name: string }) {
  const mark = AGENT_MARKS[name.toLowerCase()]
  return <span className={`bc-avatar bc-agent ${mark ? '' : 'bc-agent-fallback'}`} aria-hidden="true">
    {mark ? <svg viewBox="0 0 24 24" width="14" height="14"><path d={mark.d} fill="var(--brand)" fillRule={mark.evenodd ? 'evenodd' : undefined} /></svg>
      : ({ codex: 'Cx', claude: 'Cl' }[name] ?? (name ? name.slice(0, 2) : '助手'))}
  </span>
}

export function Ring() { return <span className="bc-ring" aria-label="运行中" data-tip="运行中" /> }

export function clock(at: number, day = false) {
  if (!at) return ''
  const time = new Date(at < 1e12 ? at * 1000 : at)
  if (day && time.toDateString() !== new Date().toDateString()) {
    const yesterday = new Date(); yesterday.setDate(yesterday.getDate() - 1)
    return time.toDateString() === yesterday.toDateString() ? '昨天' : time.toLocaleDateString('zh-CN', { month: 'numeric', day: 'numeric' })
  }
  return time.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false })
}

export function HelperStatus({ task, short = false }: { task: TeamTask; short?: boolean }) {
  if (task.state === 'running') return <span className="bc-inline"><Ring />{!short || !task.created_at ? '运行中' : ''}{task.created_at && ` ${elapsed({ ...task, created_at: task.created_at }).replace('分钟', '分')}`}</span>
  const icon = ['waiting_deps', 'queued'].includes(task.state) ? 'hourglass' : task.state === 'awaiting_confirm' ? 'ask' :
    ['failed', 'blocked', 'interrupted'].includes(task.state) ? 'failure' : ['done', 'merged'].includes(task.state) ? 'report' : 'stop'
  return <span className="bc-inline"><Icon name={icon} size={12} />{helperStateText(task.state)}</span>
}

export function BotThreadHeading({ name, title, onBack, backLabel = `返回${name}`, onCrumb = onBack, separator = '/', status, actions }: {
  name: string; title: string; onBack: () => void; backLabel?: string; onCrumb?: (() => void) | null; separator?: string; status?: ReactNode; actions?: ReactNode
}) {
  return <header className="bc-bar bc-chat-header">
    <IconButton icon="previous" label={backLabel} data-back onClick={onBack} />
    <div className="bc-crumbs bc-grow">{onCrumb ? <button type="button" className="bc-crumb bc-ell" onClick={onCrumb}>{name}</button>
      : <span className="bc-ell">{name}</span>}<span className="bc-fine">{separator}</span>
      <strong className="bc-ell">{title}</strong>{status}
    </div>
    {actions && <div className="bc-chat-actions">{actions}</div>}
  </header>
}

export function EventLine({ children }: { children: ReactNode }) {
  return <div className="bc-event bc-fine">{children}</div>
}

export function ResultFileCount({ count, added, removed }: { count: number; added?: number; removed?: number }) {
  return <span className="bc-file-count"><span className="bc-mono">{count}</span> 文件{added !== undefined && removed !== undefined &&
    <span className="bc-mono"> +{added} −{removed}</span>}</span>
}

interface BotSender {
  name: string
  supervisor?: boolean
  avatar?: Bot['avatar']
  agent?: string
  grouped?: boolean
}

export function BotMessageRow({ name, supervisor, avatar, agent, grouped, children }: BotSender & { children: ReactNode }) {
  return <div className={`bc-bot-message ${grouped ? 'bc-no-avatar' : 'bc-has-avatar'}`}>
    {!grouped && (agent !== undefined ? <HelperAvatar name={agent} /> : <BotAvatar name={name} avatar={avatar} supervisor={supervisor} />)}
    {children}
  </div>
}

export function BotBubble({ type, instruction, children, ...sender }: BotSender & {
  type?: { icon: string; label: string }; instruction?: string; children: ReactNode
}) {
  return <BotMessageRow {...sender}>
    <div className="min-w-0">
      <div className={`bc-bubble bc-card ${type ? 'bc-typed' : ''}`}>
        {children}{type && <span className="bc-message-type" data-tip={type.label}><Icon name={type.icon} size={14} label={type.label} /></span>}
      </div>
      {instruction && <div className="bc-inline bc-instruction bc-fine"><span className="bc-pill">指令</span><time>{instruction}</time></div>}
    </div>
  </BotMessageRow>
}

const legacyEvents = ['trigger', 'notice', 'inspector', 'triage_summary', 'topic_done', 'signal', 'plan_status']

export function isLegacyBotRow(m: Message) {
  return m.role === 'assistant' && !legacyEvents.includes(m.kind ?? '') && m.kind !== 'minutes' && m.kind !== 'meeting_proposal' && m.kind !== 'dm'
}

export function BotMessage({ message: m, messages, name, supervisor, grouped, plan, onPlan, onApprove }: {
  message: Message; messages: Message[]; name: string; supervisor: boolean; grouped: boolean; plan?: Plan; onPlan: (id: string) => void; onApprove: (plan: Plan) => void
}) {
  const sender = { name, supervisor, grouped }
  let content: ReactNode
  if (m.kind === 'ask') {
    content = <BotMessageRow {...sender}><BotAsk message={m} answer={answerOf(m, messages)} name={name} /></BotMessageRow>
  } else if (m.kind === 'plan_review' && m.source?.plan_id) {
    content = <BotMessageRow {...sender}><BotPlanCard id={m.source.plan_id} title={plan?.title ?? m.content} plan={plan} onPlan={onPlan} onApprove={onApprove} /></BotMessageRow>
  } else if (legacyEvents.includes(m.kind ?? '')) {
    const trigger = m.kind === 'trigger' ? triggerView(m.content) : undefined
    content = <details className="bc-system-event"><summary><EventLine>{trigger?.title || m.content.split('\n')[0] || '告知'}</EventLine></summary>
      <div className="bc-event-copy"><Markdown text={trigger?.body ?? m.content} /></div></details>
  } else if (m.kind === 'minutes' || m.kind === 'meeting_proposal' || m.kind === 'dm') {
    content = <MessageView message={m} />
  } else if (m.role === 'user') {
    const state = delivery(m, messages)
    content = <article className="bc-user-message"><div className="bc-user-bubble selectable">{m.content}
      {!!m.attachments?.length && <Attachments list={m.attachments} />}</div>
      <div className="bc-receipt bc-aux"><span className="bc-inline"><Icon name={state === 'sent' ? 'check' : 'read'} size={12} />{state === 'sent' ? '已送达' : state === 'read' ? '已读' : '已回复'}</span><time>{clock(m.created_at)}</time></div>
    </article>
  } else {
    const type = m.error ? { icon: 'failure', label: '失败' } : m.kind === 'report' ? { icon: 'report', label: '汇报' } : m.kind === 'consult' ? { icon: 'info', label: '告知' } : undefined
    content = <><BotBubble name={name} supervisor={supervisor} grouped={grouped} type={type}>
      {m.thinking && <Thinking text={m.thinking} live={!!m.streaming && !m.content} />}
      {m.content && <Markdown text={m.content} streaming={m.streaming} />}
    </BotBubble>
      {!!m.tools?.length && <details className="bc-tool-fold bc-fine"><summary>调用了 {m.tools.length} 个工具</summary><ul>{m.tools.map((t, i) => <li key={i}>{[t.name, t.args, t.error && `失败：${t.error}`].filter(Boolean).join(' · ')}</li>)}</ul></details>}
    </>
  }
  const position = isLegacyBotRow(m) ? 'bot' : legacyEvents.includes(m.kind ?? '') ? 'event' : m.role === 'user' ? 'user' : ''
  return <div className={`bc-message-wrap bc-location-${position}`} data-locate={m.id} data-seq={m.seq} tabIndex={-1}>{content}</div>
}

export function BotAsk({ message, answer, name, onReply, beforeReply, closedText, readOnly = false }: { message: Message; answer?: string; name: string; onReply?: (text: string) => Promise<unknown>; beforeReply?: ReactNode; closedText?: string; readOnly?: boolean }) {
  const [draft, setDraft] = useState('')
  const [sent, setSent] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  async function submit(text: string) {
    if (!text.trim() || busy) return
    setBusy(true); setError('')
    try {
      if (onReply) await onReply(text)
      else await replyToAsk(message.thread_id, text.trim(), message.id)
      setSent(text.trim())
    }
    catch (e) { setError((e as Error).message) }
    finally { setBusy(false) }
  }
  return <article className="bc-card bc-message-card">
    <div className="bc-aux bc-inline"><Icon name="ask" size={16} />{name} 问</div>
    <Markdown text={message.content} />
    {closedText ? <small className="bc-fine">{closedText}</small> : answer || sent ? <small className="bc-fine">你已答：{answer || sent}</small> : !readOnly && <>
      {!!message.options?.length && <div className="flex flex-wrap gap-1">{message.options.filter((o) => o !== '我来说').map((o) => <button key={o} type="button" className="bc-btn" disabled={busy} onClick={() => void submit(o)}>{o}</button>)}</div>}
      {beforeReply}
      <form className="bc-answer" onSubmit={(e) => { e.preventDefault(); void submit(draft) }}>
        <input className="bc-field bc-grow" aria-label="回答" value={draft} onChange={(e) => setDraft(e.target.value)} />
        <button className="bc-btn bc-primary" disabled={busy || !draft.trim()}>回答</button>
      </form>
    </>}
    {error && <p className="bc-fine" role="alert">{error}</p>}
  </article>
}

export function BotPlanCard({ id, title, plan, onPlan, onApprove }: { id: string; title: string; plan?: Plan; onPlan: (id: string) => void; onApprove: (plan: Plan) => void }) {
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  async function approve(plan: Plan) {
    setBusy(true); setError('')
    try { await onApprove(plan) }
    catch (e) { setError((e as Error).message) }
    finally { setBusy(false) }
  }
  return <article className="bc-card bc-message-card" data-locate={`plan-${id}`} tabIndex={-1}>
    <strong className="bc-inline"><Icon name="plan" size={16} />{title}</strong>
    {plan?.body?.approach && <p className="line-clamp-2">{plan.body.approach}</p>}
    <div className="bc-actions"><span className="bc-grow" /><button className="bc-btn" onClick={() => onPlan(id)}>看方案</button>
      {plan?.status === 'pending' && <button className="bc-btn bc-primary" disabled={busy} onClick={() => void approve(plan)}>通过</button>}
    </div>
    {error && <p className="bc-fine" role="alert">{error}</p>}
  </article>
}

/** FLIP the real DOM positions; sorting never changes focus or remounts the rows. */
export function ReorderRows({ children }: { children: ReactNode }) {
  const [scope, animate] = useAnimate<HTMLDivElement>()
  const reduced = useReducedMotion()
  const before = useRef(new Map<string, number>())
  useLayoutEffect(() => {
    const rows = [...scope.current.querySelectorAll<HTMLElement>('[data-bot-row]')]
    const next = new Map(rows.map((row) => [row.dataset.botRow!, row.offsetTop]))
    for (const row of rows) {
      const key = row.dataset.botRow!
      const delta = (before.current.get(key) ?? next.get(key)!) - next.get(key)!
      if (delta && !reduced) void animate(row, { y: [delta, 0] }, { duration: .16, ease: 'easeOut' })
    }
    before.current = next
  })
  return <div className="bc-rows bc-scroll" ref={scope}>{children}</div>
}

export function Appear({ children, fresh }: { children: ReactNode; fresh: boolean }) {
  const [scope, animate] = useAnimate<HTMLDivElement>()
  const reduced = useReducedMotion()
  useEffect(() => {
    if (fresh && !reduced && scope.current) void animate(scope.current, { opacity: [0, 1], y: [4, 0] }, { duration: .12, ease: 'easeOut' })
  }, [fresh, reduced, animate, scope])
  return <div className="bc-motion-row" ref={scope}>{children}</div>
}
