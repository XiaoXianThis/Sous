import { useEffect, useId, useState } from 'react'
import { api } from '../lib/api'
import type { Bot, BotCollaboration, BotCollaborationDetail, BotCollaborationMessage, BotCollaborationQuestion } from '../lib/bot-api'
import { collaborationEnded, collaborationMessageState, collaborationQuestionTime, collaborationStopReason, type collaborationSummaryGroups } from '../lib/bot-collaboration'
import type { Message } from '../lib/types'
import { BotBubble, BotThreadHeading, EventLine, clock } from './BotParts'
import ChatView from './ChatView'
import { confirmAction } from './ConfirmAction'
import Markdown from './Markdown'

const meetingDate = (at: number, year = false) => new Date(at).toLocaleDateString('zh-CN', { year: year ? 'numeric' : undefined, month: 'long', day: 'numeric' })
const meetingTime = (at?: number) => at ? `${meetingDate(at, true)} ${clock(at)}` : ''

function meetingTopic({ topic, started_at, ended_at }: BotCollaboration) {
  const date = started_at || ended_at
  return topic?.trim() || (date ? `未命名会议（${meetingDate(date)}）` : '未命名会议')
}

function meetingTip(item: BotCollaboration) {
  const from = meetingTime(item.started_at), to = meetingTime(item.ended_at)
  const range = from && to ? `${from} – ${to}` : from ? `${from} 起` : to
  return [meetingTopic(item), range].filter(Boolean).join('\n')
}

export function CollaborationEntry({ item, peer, onOpen }: { item: BotCollaboration; peer?: string; onOpen: () => void }) {
  const ended = collaborationEnded(item)
  const reason = collaborationStopReason(item.stop_reason)
  if (!peer && item.legacy_thread_id) return <button type="button" className="bc-handoff bc-pill bc-collab-entry bc-collab-legacy-single" data-tip={meetingTip(item)} onClick={onOpen}>
    <span className="bc-ell">↔ 旧会议：{meetingTopic(item)}</span><span className="shrink-0"> · {item.ended_at ? '已结束' : '只读'}</span>
  </button>
  return <button type="button" className="bc-handoff bc-pill bc-collab-entry" onClick={onOpen}>
    {ended ? `与 ${peer} 的协作已结束 · ${reason}` : <>↔ 与 {peer} 协作：{item.topic}{item.paused_reason
      ? <span className="bc-fine"> · 已暂停</span> : <span className="bc-collab-running" role="img" aria-label="进行中" />}</>}
  </button>
}

export const collaborationSummaryAnchor = (id: string) => `collaboration-summary:${id}`

export function CollaborationSummaries({ rows, name, returnedTo, onOpen }: {
  rows: ReturnType<typeof collaborationSummaryGroups>[number]; name: (id: string) => string; returnedTo?: string
  onOpen: (id: string, owner: string, summaryId: string) => void
}) {
  const [expanded, setExpanded] = useState(() => rows.some(({ id }) => returnedTo === collaborationSummaryAnchor(id)))
  const listId = useId()
  const first = rows[0]
  if (!first) return null
  const collapsible = rows.length >= 3
  return <>
    {collapsible && <EventLine><button type="button" className="bc-collab-event" aria-expanded={expanded} aria-controls={listId} onClick={() => setExpanded(!expanded)}>
      {name(first.sender)} ↔ {name(first.recipient)} 协作中 · {rows.length} 条往来
    </button></EventLine>}
    <div id={listId} hidden={collapsible && !expanded} className="bc-collab-summaries">
      {rows.map((row) => <EventLine key={row.id}><button type="button" className="bc-collab-event bc-location-event" data-locate={collaborationSummaryAnchor(row.id)} onClick={() => onOpen(row.collaboration_id, row.sender, row.id)}>
        {name(row.sender)} → {name(row.recipient)}：{row.summary}
      </button></EventLine>)}
    </div>
  </>
}

export function CollaborationBubble({ sender, message }: { sender: { name: string; avatar?: Bot['avatar'] }; message: Pick<BotCollaborationMessage, 'body' | 'state' | 'intent'> }) {
  const status = collaborationMessageState(message.state)
  return <BotBubble name={sender.name} avatar={sender.avatar}>
    <div className="bc-aux">{sender.name}</div>
    <div className={status ? 'bc-collab-muted' : undefined}>
      {message.intent === 'ask' && <small className="bc-aux">提问</small>}
      <Markdown text={message.body} />
      {status && <small className="bc-aux">· {status}</small>}
    </div>
  </BotBubble>
}

interface Owner { name: string; conversationId: string }

export function CollaborationFooter({ item, onStop }: { item: BotCollaboration; onStop: (id: string) => Promise<void> }) {
  const [stopping, setStopping] = useState(false)
  const description = useId()
  const at = item.ended_at
  if (collaborationEnded(item)) return <p className="bc-fine bc-collab-footer">
    协作已结束 · {collaborationStopReason(item.stop_reason)}{at != null && <> · <time dateTime={new Date(at).toISOString()}>{new Date(at).toLocaleDateString('zh-CN')} {clock(at)}</time></>}
  </p>
  return <div className="bc-fine bc-collab-footer">
    {item.paused_reason && <p className="mb-2">本小时自动轮数已用完，已暂停{item.resume_at != null && <> · <time dateTime={new Date(item.resume_at).toISOString()}>{clock(item.resume_at)}</time> 后继续</>}</p>}
    <div className="bc-inline flex-wrap justify-center">
      <button type="button" className="bc-btn" aria-describedby={description} disabled={stopping} onClick={() => {
        confirmAction('叫停这条协作？', '其他协作和已派出的任务不会停止。', '叫停', async () => {
          setStopping(true)
          try { await onStop(item.id) } finally { setStopping(false) }
        })
      }}>叫停协作</button>
      <span id={description}>只叫停这条协作。</span>
    </div>
  </div>
}

export function CollaborationThread({ item, detail, owner, peer, bots, locate, backLabel, onBack, onOwner, onStop }: {
  item: BotCollaboration; detail?: BotCollaborationDetail; owner: Owner; peer?: string; bots: Record<string, Bot>
  locate?: { id: string; nonce: number }; backLabel?: string; onBack: () => void; onOwner: () => void; onStop: (id: string) => Promise<void>
}) {
  const legacyId = item.legacy_thread_id
  const [history, setHistory] = useState<Message[]>([])
  const [more, setMore] = useState(false)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState(false)
  useEffect(() => {
    if (!legacyId) return
    let alive = true
    void api.messages(encodeURIComponent(legacyId)).then(({ messages }) => {
      if (alive) { setHistory(messages); setMore(messages.length >= 50) }
    }, () => { if (alive) setError(true) })
    return () => { alive = false }
  }, [legacyId])
  const ordered = [...(detail?.messages ?? [])].sort((a, b) => a.seq - b.seq)
  const rows = new Map(legacyId ? [] : ordered.map((m) => [m.id, m]))
  const messages: Message[] = legacyId ? [...history].sort((a, b) => a.seq - b.seq) : ordered.map((m) => ({
    id: m.id, thread_id: item.id, seq: m.seq, created_at: m.created_at, role: 'assistant', content: m.body,
  }))
  const earlier = legacyId && more && <EventLine><button type="button" disabled={loading} onClick={() => {
    setLoading(true); setError(false)
    void api.messages(encodeURIComponent(legacyId), messages[0]?.seq).then(({ messages: older }) => {
      setMore(older.length >= 50); setHistory((previous) => [...older, ...previous])
    }, () => setError(true)).finally(() => setLoading(false))
  }}>加载更早的消息</button></EventLine>
  const title = peer ? `与 ${peer} 协作` : `旧会议：${meetingTopic(item)}`
  return <ChatView threadId={`collaboration:${item.id}`} title={title} avatar={null} label="协作线程" placeholder="" disabled
    empty={<p className="bc-fine">{error ? '无法读取消息' : !legacyId && !detail ? '正在读取消息…' : '暂无消息'}</p>}
    readOnlyFooter={<CollaborationFooter item={item} onStop={onStop} />}
    bot={{ authoritative: true, header: <BotThreadHeading name={owner.name} title={title} separator="›" onBack={onBack} backLabel={backLabel} onCrumb={owner.conversationId ? onOwner : null}
      status={legacyId && peer && <span className="bc-fine shrink-0">旧会议</span>} />,
      recipient: null, mention: null, messages, threadIds: [], earlier, locate,
      extra: error && messages.length > 0 ? <EventLine>无法读取消息</EventLine> : undefined,
      content: (entry) => {
        if (entry.kind !== 'message') return null
        const m = rows.get(entry.message.id)
        if (m) return <div className="bc-message-wrap bc-location-bot" data-locate={m.id} tabIndex={-1}>
          <CollaborationBubble sender={bots[m.sender] ?? { name: m.sender }} message={m} />
        </div>
        return <BotBubble name={entry.message.role === 'user' ? '我' : owner.name}><Markdown text={entry.message.content} /></BotBubble>
      },
    }} />
}

export function CollaborationQuestionTimer({ question }: { question: BotCollaborationQuestion }) {
  const [now, setNow] = useState(Date.now)
  useEffect(() => {
    if (question.deadline == null || question.holder_layer === 'user') return
    const update = () => setNow(Date.now())
    update()
    const timer = setInterval(update, 1_000)
    return () => clearInterval(timer)
  }, [question.deadline, question.holder_layer])
  const label = collaborationQuestionTime(question, now)
  return label && <small className={`bc-fine bc-ell block${label.warning ? ' bc-collab-warning' : ''}`}>{label.text}</small>
}

export function CollaborationQueueRows({ rows }: { rows: { id: string; name: string; count: number }[] }) {
  return rows.filter(({ count }) => count > 0).map(({ id, name, count }) => <div className="bc-quota bc-collab-queue" key={id}>
    <span className="bc-aux bc-ell">待处理 · {name}</span><small className={`bc-fine${count >= 40 ? ' bc-collab-warning' : ''}`}>{count}/50</small>
  </div>)
}
