import { useEffect, useId, useRef, useState, type ReactNode } from 'react'
import type { Bot, BotMessage, BotReceipt, BotTeamItem, BotTodo, BotWorkWarning } from '../lib/bot-api'
import { helperApi, type HelperTask } from '../lib/helper-tasks'
import { mergeReason, statusCategory, workStatus } from '../lib/bot-work-view'
import { PathListPopup, TaskPhase, useDeadline } from './BotWorkParts'
import { botResultTaskId, taskOf } from '../lib/bot-result'
import type { TeamTask } from '../lib/bot-scene'
import { topicsApi, type Plan } from '../lib/topics-plans'
import type { Message } from '../lib/types'
import { Appear, BotAsk, BotBubble, BotMessageRow, BotPlanCard, clock, EventLine, ResultFileCount } from './BotParts'
import Fold from './Fold'
import Icon from './Icon'
import Markdown from './Markdown'
import { Attachments } from './Message'
import { RecipientList, type RecipientRow } from './ChatView'
import { Popover, PopoverContent, PopoverTrigger } from './ui/popover'

// ChatView owns scrolling, attachments and the composer. The Bot projection
// supplies its own timeline order and doesn't use the old delivery inference.
export function toTimelineMessage(m: BotMessage): Message {
  return { id: m.id, thread_id: m.conversation_id, role: m.from === 'user' ? 'user' : 'assistant',
    content: m.body, created_at: m.created_at, seq: m.seq, attachments: m.attachments, options: m.options }
}

const receiptUI = { sending: ['hourglass', '发送中'], delivered: ['check', '已送达'], read: ['read', '已读'], replied: ['reply', '已回复'] } as const

function Receipt({ receipt, names, many, at, resendRows }: { receipt: BotReceipt; names?: Record<string, Bot>; many: boolean; at: number; resendRows?: RecipientRow[] }) {
  const undelivered = receipt.state === 'undelivered'
  const stopped = undelivered && receipt.reason === 'stopped'
  const [icon, text] = undelivered ? ['stop', stopped ? '已叫停 · 未送达' : receipt.reason === 'expired' ? '已过期 · 未送达' : '会话已丢失 · 未送达'] : receiptUI[receipt.state as keyof typeof receiptUI]
  return <div className="bc-receipt bc-aux" data-receipt-state={receipt.state}>
    {many && names?.[receipt.recipient.slice(4)]?.name}
    <span className={`bc-inline${undelivered ? ' bc-faint' : ''}`} data-tip={stopped ? '叫停时未确认送达' : undefined}><Icon name={icon} size={12} />{text}{!undelivered && receipt.session_lost && ' · 会话已丢失'}</span>
    {stopped && !!resendRows?.length && <ResendPicker rows={resendRows} />}
    <time>{clock(receipt.replied_at ?? receipt.read_at ?? receipt.delivered_at ?? at)}</time>
  </div>
}

function ResendPicker({ rows }: { rows: RecipientRow[] }) {
  const id = useId()
  const content = useRef<HTMLDivElement>(null)
  const selected = useRef(false)
  const [open, setOpen] = useState(false)
  const [active, setActive] = useState(0)
  const index = Math.min(active, rows.length - 1)
  const choose = (row: RecipientRow) => { selected.current = true; setOpen(false); row.choose() }
  return <Popover open={open} onOpenChange={(next) => { setOpen(next); if (next) { selected.current = false; setActive(0) } }}>
    <PopoverTrigger asChild><button type="button" className="bc-btn bc-resend">发给…</button></PopoverTrigger>
    <PopoverContent ref={content} side="top" align="start" className="bc-recipient-popup" aria-label="收件人"
      onOpenAutoFocus={(e) => { e.preventDefault(); content.current?.querySelector<HTMLElement>('[role=listbox]')?.focus() }}
      onCloseAutoFocus={e => { if (selected.current) e.preventDefault() }}
      onKeyDown={e => {
        if (e.nativeEvent.isComposing) return
        if (e.key === 'Enter') { e.preventDefault(); choose(rows[index]) }
        if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
          e.preventDefault()
          const next = (index + (e.key === 'ArrowDown' ? 1 : -1) + rows.length) % rows.length
          setActive(next)
          document.getElementById(`${id}-${next}`)?.scrollIntoView?.({ block: 'nearest' })
        }
      }}>
      <RecipientList id={id} active={index} rows={rows} setActive={setActive} choose={choose} takeFocus />
    </PopoverContent>
  </Popover>
}

function LinkedPlan({ id, title, pending, onPlan, onApprove }: { id: string; title: string; pending: boolean; onPlan: (id: string) => void; onApprove: (plan: Plan) => Promise<void> }) {
  const [plan, setPlan] = useState<Plan>()
  useEffect(() => {
    if (!pending) return
    let live = true
    void topicsApi.plan(id).then((v) => { if (live) setPlan(v.plan) }, () => {})
    return () => { live = false }
  }, [id, pending])
  return <BotPlanCard id={id} title={plan?.title ?? title} plan={pending ? plan : undefined} onPlan={onPlan} onApprove={onApprove} />
}

function LinkedResult({ id, body, result, todo, warnings, onResult }: { id: string; body: string; result?: BotTeamItem; todo?: BotTodo; warnings: BotWorkWarning[]; onResult: (id: string) => void }) {
  const [merge, setMerge] = useState<HelperTask['merge']>()
  const pending = todo?.kind === 'blocked_change'
  const warningRevision = warnings.map((item) => `${item.id}:${item.revision}`).join(',')
  useEffect(() => {
    if (!pending) return
    let live = true
    void helperApi.get(id).then((task) => { if (live) setMerge(task.merge) }, () => { if (live) setMerge(undefined) })
    return () => { live = false }
  }, [id, pending, result?.updated_at, warningRevision])
  const code = pending ? merge?.blocked_code : undefined
  const warning = merge?.warning_id ? warnings.find((item) => item.id === merge.warning_id) : undefined
  const text = code ? `${mergeReason(code)}${warning ? ` · ${warning.path_count} 个文件` : ''}` : ''
  return <article className="bc-card bc-message-card">
    <strong className="bc-inline"><Icon name="report-solid" size={16} />{result?.title || todo?.title || '成果'}</strong>
    {result?.file_count !== undefined && <ResultFileCount count={result.file_count} />}
    {text && (warning?.paths.length ? <PathListPopup data={warning} trigger={<button type="button" className="bc-fine bc-work-warning text-left">{text}</button>} />
      : <p className="bc-fine bc-work-warning">{text}</p>)}
    {body && <Fold text={body} />}
    {result && <div className="bc-actions"><span className="bc-grow">{result.state === 'merged' && <span className="bc-pill">已合并</span>}</span>
      <button type="button" className="bc-btn" onClick={() => onResult(id)}>详情</button></div>}
  </article>
}

/** The finished part of an anchored task card: change count, summary and details. */
function TaskDone({ id, report, result, onResult }: { id: string; report: BotMessage; result?: BotTeamItem; onResult: (id: string) => void }) {
  return <div className="bc-task-done">
    {result?.file_count !== undefined && <ResultFileCount count={result.file_count} />}
    {report.summary && <p className="bc-ell">{report.summary}</p>}
    <div className="bc-actions"><span className="bc-grow">{result?.state === 'merged' && <span className="bc-pill">已合并</span>}</span>
      <button type="button" className="bc-btn" onClick={() => onResult(id)}>详情</button></div>
  </div>
}

function Handoff({ children, jump }: { children: ReactNode; jump: () => void }) {
  return <button type="button" className="bc-handoff bc-pill bc-ell" onClick={jump}>{children}</button>
}

// Core keeps the stored text as 「↪ 已移交 X」 / 「↪ 已发给 X」 for older clients.
const handoffTarget = (text: string) => text.replace(/^↪\s*已(?:移交|发给)\s*/, '').trim()

function timelineKind(message: BotMessage, todo?: BotTodo) {
  const jump = message.handoff
  if (message.presentation === 'event' && jump?.target_conversation_id && jump.target_message_id) return 'handoff'
  if (message.presentation === 'run_log') return 'run_log'
  if (message.kind === 'ask' && !message.legacy && message.from !== 'user') return 'ask'
  if ((todo?.action?.type === 'review_plan' || message.about.some((a) => a.type === 'plan')) && (todo?.kind === 'plan' || message.presentation === 'todo')) return 'plan'
  if (botResultTaskId(message, todo)) return 'result'
  if (message.kind === 'delegate' && message.from !== 'user') return 'delegate'
  return message.presentation === 'event' ? 'event' : message.from === 'user' ? 'user' : 'bubble'
}

export function isBotTimelineRow(message: BotMessage, todo?: BotTodo, followUp?: string) {
  const kind = timelineKind(message, todo)
  return !followUp && kind !== 'user' && kind !== 'handoff' && kind !== 'event' && kind !== 'run_log'
}

export function BotTimelineMessage({ message, remote, sender, names, teamItem, result, grouped, answer, readOnly, todo, stopped, warnings = [], task, report, followUp, followUpTask, followUpTodo, note, onLocate, onReply, onPlan, onApprove, onJump, supervisorMain, onResult, onAccess, resendRows }: {
  message: Message; remote?: BotMessage; sender?: Bot; names?: Record<string, Bot>; teamItem?: TeamTask; result?: BotTeamItem; warnings?: BotWorkWarning[];
  resendRows?: RecipientRow[]
  grouped: boolean; answer?: string; readOnly: boolean; todo?: BotTodo; stopped?: boolean;
  /** Live status and latest report for the task this delegate anchors. */
  task?: TeamTask; report?: BotMessage;
  /** Set on a later card about an already anchored task: the anchor message id. */
  followUp?: string; onLocate?: (id: string) => void;
  /** Live state of the follow-up's task, and whether an open blocked-work todo shows its reason. */
  followUpTask?: Pick<TeamTask, 'state' | 'phase'>; followUpTodo?: BotTodo;
  /** The supervisor's full handoff note, hidden as its own message; the row shows its summary. */
  note?: string;
  onReply?: (text: string) => Promise<unknown>; onPlan: (id: string) => void; onApprove: (plan: Plan) => Promise<void>;
  onJump?: (conversation: string, message: string) => void; supervisorMain?: string; onResult: (id: string) => void; onAccess?: (id: string) => void;
}) {
  const name = sender?.name ?? 'Sous'
  const row = { name, avatar: sender?.avatar, supervisor: sender?.kind === 'supervisor', grouped,
    agent: remote?.from.startsWith('agent:') ? teamItem?.helper ?? '' : undefined }
  const planId = todo?.action?.type === 'review_plan' ? todo.action.object_id : remote?.about.find((a) => a.type === 'plan')?.id
  const taskId = botResultTaskId(remote, todo)
  const kind = followUp ? 'followup' : remote ? timelineKind(remote, todo) : message.role === 'user' ? 'user' : 'bubble'
  const recordedOutcome = remote?.expired_outcome
  const explicitlyStopped = stopped || remote?.closed_reason === 'stopped'
  const deadline = useDeadline(kind === 'ask' && !explicitlyStopped && !recordedOutcome ? todo?.deadline ?? remote?.deadline : undefined)
  const jump = remote?.handoff
  const receipts = remote?.receipts ?? []
  const eventRow = kind === 'event' || kind === 'handoff' || kind === 'followup'
  const summary = remote?.summary
  let content: ReactNode
  if (kind === 'followup' && followUp) {
    const current = followUpTask ?? result
    const label = statusCategory(current?.state ?? '', current?.phase, !!followUpTodo)
    const status = current && workStatus(current)
    const repeated = label === '等你处理' && summary === followUpTodo?.title
    const text = repeated || !summary ? label : `${label} · ${summary}`
    const icon = label === '完成' ? (status === 'stopped' || status === 'discarded' ? 'stop' : 'report-solid') : undefined
    content = <EventLine><button type="button" className="bc-inline min-w-0" onClick={() => onLocate?.(followUp)}>
      {icon && <Icon name={icon} size={12} />}<span className="bc-ell">{text}</span>
    </button></EventLine>
  } else if (kind === 'handoff' && jump?.target_conversation_id && jump.target_message_id && onJump) {
    const { target_conversation_id, target_message_id } = jump
    content = <Handoff jump={() => onJump(target_conversation_id, target_message_id)}>
      {summary ? <>↪ 交给 {handoffTarget(message.content)}<span className="bc-faint"> · {summary}</span></> : message.content}
    </Handoff>
  } else if (kind === 'ask' && remote) {
    const answered = receipts.some((r) => r.recipient === 'user' && r.state === 'replied')
    const closedText = explicitlyStopped ? '已叫停 · 已关闭' : recordedOutcome === 'reminded' ? '已过期 · 已提醒负责人'
      : recordedOutcome === 'closed' ? '已过期 · 已关闭' : deadline.expired && !answer && !answered ? '已过期' : undefined
    content = <BotMessageRow {...row}><BotAsk message={message} name={row.agent || name} answer={answer} onReply={onReply} closedText={closedText}
      beforeReply={deadline.left && remote.from.startsWith('agent:') ? <p className="bc-fine">{deadline.left} 分后过期</p> : undefined}
      readOnly={readOnly || !onReply || !remote.to.includes('user') || answered} /></BotMessageRow>
  } else if (kind === 'plan' && planId) {
    content = <BotMessageRow {...row}><LinkedPlan key={planId} id={planId} title={todo?.title ?? message.content} pending={!readOnly && todo?.kind === 'plan'} onPlan={onPlan} onApprove={onApprove} /></BotMessageRow>
  } else if (kind === 'result' && taskId) {
    content = <BotMessageRow {...row}><LinkedResult key={taskId} id={taskId} body={message.content} result={result} todo={todo} warnings={warnings} onResult={onResult} /></BotMessageRow>
  } else if (todo?.kind === 'access' && todo.action?.type === 'open_access' && onAccess && !readOnly) {
    const accessId = todo.action.object_id
    content = <BotMessageRow {...row}><article className="bc-card bc-message-card"><strong className="bc-inline"><Icon name="shield" size={16} />{todo.title}</strong>
      <div className="bc-actions"><span className="bc-grow" /><button type="button" className="bc-btn" onClick={() => onAccess(accessId)}>查看授权</button></div></article></BotMessageRow>
  } else if (eventRow) {
    content = <details className="bc-system-event"><summary><EventLine>{message.content.split('\n')[0] || '告知'}</EventLine></summary>
      <div className="bc-event-copy"><Markdown text={message.content} /></div></details>
  } else if (kind === 'run_log' && remote?.run_log) {
    content = <details className="bc-tool-fold bc-run-log bc-fine"><summary>运行日志 · {remote.run_log.split('\n').length} 行</summary>
      <pre className="bc-mono whitespace-pre-wrap break-all selectable">{remote.run_log}</pre></details>
  } else if (kind === 'user') {
    content = <article className="bc-user-message"><div className="bc-user-bubble selectable">{message.content}
      {!!message.attachments?.length && <Attachments list={message.attachments} />}</div>
      {receipts.map((receipt) => <Receipt key={receipt.recipient} receipt={receipt} names={names} many={receipts.length > 1} at={message.created_at} resendRows={resendRows} />)}
      {remote?.to.some((id) => id.startsWith('agent:')) && remote.copies.flatMap((id) => {
        const copy = id.startsWith('bot:') ? names?.[id.slice(4)] : undefined
        return copy ? [<div key={id} className="bc-receipt bc-fine">已抄送 {copy.name}</div>] : []
      })}
    </article>
  } else {
    const type = kind === 'delegate' ? { icon: 'forward', label: '委派' } : remote?.kind === 'report' ? { icon: 'report', label: '汇报' } : remote?.kind === 'info' ? { icon: 'info', label: '告知' } : undefined
    const target = remote?.to.find((id) => id.startsWith('agent:') || id.startsWith('bot:') || id.startsWith('helper:'))
    const delegateTask = kind === 'delegate' ? taskOf(remote) : undefined
    const brief = <><Markdown text={message.content} streaming={message.streaming} />
      {!!message.attachments?.length && <Attachments list={message.attachments} />}</>
    content = <BotBubble {...row} type={type} instruction={remote?.authority === 'instruction' ? clock(message.created_at) : undefined}>
      {kind === 'delegate' ? <div className="bc-delegate" data-task={delegateTask}>
        {target && <strong className="bc-inline bc-aux"><Icon name="forward" size={14} /><span className="bc-ell">{names?.[target.slice(4)]?.name ?? target.split(':')[1]}
          {summary && <span className="bc-faint"> · {summary}</span>}</span></strong>}
        {remote?.quote && <blockquote><span className="bc-pill">原话</span><Markdown text={remote.quote.body} />
          {!!remote.quote.attachments.length && <Attachments list={remote.quote.attachments} />}</blockquote>}
        {summary ? <details className="bc-brief"><summary>说明</summary>{brief}</details> : brief}
        {task && !report && <p className="bc-fine"><TaskPhase task={task} hideUnknown={!task.agentId && !task.deliveryModes && !task.phase} /></p>}
        {report && delegateTask && <TaskDone id={delegateTask} report={report} result={result} onResult={onResult} />}
      </div> : <>
        {remote?.handoff?.original_message_id && remote.quote && <details className="bc-tool-fold bc-fine"><summary>原话</summary><Markdown text={remote.quote.body} />
          {!!remote.quote.attachments.length && <Attachments list={remote.quote.attachments} />}</details>}
        {brief}
      </>}
    </BotBubble>
  }
  return <Appear fresh={!message.streaming && message.created_at > Date.now() - 1500}>
    {!eventRow && jump?.by && jump.original_message_id && supervisorMain && onJump &&
      <Handoff jump={() => onJump(supervisorMain, jump.original_message_id!)}>↪ 主管 移交了你的原话{summary && <span className="bc-faint"> · {summary}</span>}</Handoff>}
    {!eventRow && jump?.by && note && note !== summary && <details className="bc-tool-fold bc-fine"><summary>主管备注</summary><Fold text={note} /></details>}
    <div className={`bc-message-wrap bc-location-${eventRow ? 'event' : kind === 'user' ? 'user' : 'bot'}`} data-locate={message.id}
      data-seq={message.seq || undefined} data-streaming={message.streaming ? '' : undefined} tabIndex={-1}>{content}</div>
  </Appear>
}
