import { useEffect, useId, useRef, useState, type ReactNode } from 'react'
import type { Bot, BotMessage, BotReceipt, BotRelay, BotTeamItem, BotTodo, BotWorkWarning, ModelFailureCause } from '../lib/bot-api'
import { helperApi, type HelperTask } from '../lib/helper-tasks'
import { PathListPopup, useDeadline } from './BotWorkParts'
import { botResultTaskId, taskOf, taskResultSummary, taskTimelineStatus, type TaskFollowUpRow } from '../lib/bot-result'
import type { TeamTask } from '../lib/bot-scene'
import { topicsApi, type Plan } from '../lib/topics-plans'
import type { Message } from '../lib/types'
import { Appear, BotAsk, BotBubble, BotMessageRow, BotPlanCard, clock, EventLine, ResultFileCount } from './BotParts'
import Fold from './Fold'
import { useReviewRetryRequested } from './RetryReviewAction'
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

type ModelFailureLine = { recipient: string; turnNo: number; retryable: boolean; reason?: NonNullable<BotMessage['model_failure']>['reason']; cause?: ModelFailureCause; httpStatus?: number; retryAttempt?: number; retryExhausted?: boolean; onModelSettings?: () => void; onRetry?: () => Promise<void>; onTeam?: () => void }

// Short label for the receipt line, and a longer explanation behind 详情.
// Only Core's closed cause codes and the HTTP status reach this; never a body.
const causeUI: Record<ModelFailureCause, (status?: number) => [string, string]> = {
  upstream_error: (s) => [s ? `上游返回 ${s}` : '上游服务出错', '模型服务暂时出错，通常稍后重试即可。'],
  timeout: (s) => [s ? `请求超时（${s}）` : '请求超时', '模型服务在规定时间内没有返回。'],
  rate_limited: () => ['请求过于频繁', '模型服务限制了请求速度，稍等片刻再重试。'],
  quota_exhausted: () => ['额度已用完', '模型账号的额度或余额已用完，充值或更换模型后再重试。'],
  auth_failed: (s) => [`鉴权失败${s ? `（${s}）` : ''}`, '模型服务拒绝了凭据。检查模型设置里的密钥是否有效。'],
  model_unavailable: () => ['模型不可用', '所选模型不存在或当前账号无权使用。检查模型设置。'],
  context_too_long: () => ['内容超出模型上限', '这轮对话的内容超出了模型能处理的长度。'],
  bad_request: (s) => [`请求被拒绝${s ? `（${s}）` : ''}`, '模型服务认为这次请求无效。若重试仍失败，检查模型设置。'],
  network: () => ['网络连接失败', '无法连接到模型服务，或连接中途断开。检查网络后重试。'],
  stream_error: () => ['返回中断', '模型服务在返回过程中报错。'],
}

function ModelFailureReceipt({ failure, name, at, ordinary }: { failure: ModelFailureLine; name?: string; at: number; ordinary: ReactNode }) {
  const starting = useRef(false)
  const [state, setState] = useState<'idle' | 'pending' | 'accepted' | 'failed'>('idle')
  const [detail, setDetail] = useState(false)
  const detailId = useId()
  async function retry() {
    if (!failure.onRetry || starting.current) return
    starting.current = true
    setState('pending')
    try {
      await failure.onRetry()
      setState('accepted')
    } catch {
      starting.current = false
      setState('failed')
    }
  }
  if (failure.retryAttempt) return <div className="bc-receipt bc-fine bc-model-failure" data-receipt-state="model_retrying" role="status">
    {name}<span>模型暂时没响应，正在重试（{failure.retryAttempt}/3）</span><time>{clock(at)}</time>
  </div>
  if (failure.reason === 'model_unconfirmed') return <div className="bc-receipt bc-fine bc-model-failure" data-receipt-state="model_failed">
    {name}<span>上次模型请求的结果未确认，未自动重试。</span><time>{clock(at)}</time>
  </div>
  if (state === 'accepted' && failure.retryable) return ordinary
  const cause = !failure.reason && failure.cause ? causeUI[failure.cause]?.(failure.httpStatus) : undefined
  const rejected = !failure.reason && (failure.cause === 'auth_failed' || failure.cause === 'quota_exhausted')
  if (rejected || failure.retryExhausted) return <div className="bc-receipt bc-fine bc-model-failure" data-receipt-state="model_failed" data-cause={failure.cause} aria-busy={state === 'pending'}>
    {name}<span>未回复 · {rejected ? '模型拒绝了请求' : '模型调用失败'}</span>
    {rejected ? failure.onModelSettings && <button type="button" onClick={failure.onModelSettings}>打开模型设置</button>
      : failure.onRetry && <button type="button" disabled={state === 'pending'} onClick={() => void retry()}>{state === 'pending' ? '正在重试…' : '重试'}</button>}
    {state === 'failed' && <span role="status">重试未完成，请稍后再试</span>}
    <time>{clock(at)}</time>
    {cause && <p className="bc-model-failure-detail">{cause[0]}。</p>}
  </div>
  const label = failure.reason === 'tool_arguments' ? '工具参数无效'
    : failure.reason === 'model_limit' ? '本轮模型调用达到上限' : cause ? `模型调用失败 · ${cause[0]}` : '模型调用失败'
  return <div className="bc-receipt bc-fine bc-model-failure" data-receipt-state="model_failed" data-cause={cause ? failure.cause : undefined} aria-busy={state === 'pending'}>
    {name}<span>未回复 · {label}{!failure.retryable && ' · 可能已部分执行'}</span>
    {failure.reason === 'tool_arguments' && <span>模型生成的操作参数不符合要求</span>}
    {!cause && failure.retryable && failure.onRetry && <span>重试会继续处理原消息，不用再发一遍</span>}
    {cause && <button type="button" className="bc-model-failure-toggle" aria-expanded={detail} aria-controls={detailId} onClick={() => setDetail(!detail)}>详情</button>}
    {failure.retryable ? failure.onRetry && <button type="button" disabled={state === 'pending'} onClick={() => void retry()}>{state === 'pending' ? '正在重试…' : '重试'}</button>
      : failure.onTeam && <button type="button" onClick={failure.onTeam}>查看团队</button>}
    {state === 'failed' && <span role="status">重试未完成，请稍后再试</span>}
    <time>{clock(at)}</time>
    {cause && detail && <p id={detailId} className="bc-model-failure-detail">{cause[1]}{failure.retryable && failure.onRetry && '重试会继续处理原消息，不用再发一遍。'}</p>}
  </div>
}

function Receipt({ receipt, names, many, at, resendRows, onLocate, failure }: { receipt: BotReceipt; names?: Record<string, Bot>; many: boolean; at: number; resendRows?: RecipientRow[]; onLocate?: (id: string) => void; failure?: ModelFailureLine }) {
  const undelivered = receipt.state === 'undelivered'
  const stopped = undelivered && receipt.reason === 'stopped'
  const [icon, text] = undelivered ? ['stop', stopped ? '已叫停 · 未送达' : receipt.reason === 'expired' ? '已过期 · 未送达' : '会话已丢失 · 未送达'] : receiptUI[receipt.state as keyof typeof receiptUI]
  const name = many ? names?.[receipt.recipient.slice(4)]?.name : undefined
  const receivedAt = receipt.replied_at ?? receipt.read_at ?? receipt.delivered_at ?? at
  const ordinary = <div className="bc-receipt bc-aux" data-receipt-state={receipt.state}>
    {name}
    {receipt.state === 'replied' && receipt.reply_message_id && onLocate
      ? <button type="button" className="bc-inline" onClick={() => onLocate(receipt.reply_message_id!)}><Icon name={icon} size={12} />{text}</button>
      : <span className={`bc-inline${undelivered ? ' bc-faint' : ''}`} data-tip={stopped ? '叫停时未确认送达' : undefined}><Icon name={icon} size={12} />{text}{!undelivered && receipt.session_lost && ' · 会话已丢失'}</span>}
    {stopped && !!resendRows?.length && <ResendPicker rows={resendRows} />}
    <time>{clock(receivedAt)}</time>
  </div>
  return failure?.recipient === receipt.recipient && (receipt.state === 'delivered' || receipt.state === 'read')
    ? <ModelFailureReceipt key={failure.turnNo} failure={failure} name={name} at={receivedAt} ordinary={ordinary} /> : ordinary
}

/** A message the supervisor moved: replied only once the lead itself answers the copy. */
function RelayReceipt({ relay, names, at, onJump, onRetry, onModelSettings }: { relay: BotRelay; names?: Record<string, Bot>; at: number;
  onJump?: (conversation: string, message: string) => void; onModelSettings?: () => void; onRetry?: (relay: BotRelay, turnNo: number) => Promise<void> }) {
  const lead = names?.[relay.recipient.slice(4)]?.name ?? '负责人'
  if (relay.state === 'replied' && relay.reply_message_id) {
    const target = relay.reply_message_id
    return <div className="bc-receipt bc-aux bc-relay" data-receipt-state="replied">
      {onJump ? <button type="button" className="bc-inline min-w-0" onClick={() => onJump(relay.conversation_id, target)}>
        <Icon name="reply" size={12} />{lead} 已回复</button> : <span className="bc-inline"><Icon name="reply" size={12} />{lead} 已回复</span>}
      {relay.reply && <span className="bc-ell bc-relay-reply selectable">{relay.reply}</span>}
      <time>{clock(relay.replied_at ?? at)}</time>
    </div>
  }
  const ordinary = <div className="bc-receipt bc-aux bc-relay" data-receipt-state="relayed">
    <span className="bc-inline"><Icon name="forward" size={12} />已转给 {lead}</span><time>{clock(at)}</time></div>
  const f = relay.model_failure
  if (!f || (relay.state !== 'delivered' && relay.state !== 'read')) return ordinary
  const failure: ModelFailureLine = { recipient: relay.recipient, turnNo: f.turn_no, retryable: f.retryable === true, reason: f.reason,
    cause: f.cause, httpStatus: f.http_status, retryAttempt: f.retry_attempt, retryExhausted: f.retry_exhausted, onModelSettings,
    onRetry: onRetry && f.retryable === true ? () => onRetry(relay, f.turn_no) : undefined }
  return <ModelFailureReceipt key={f.turn_no} failure={failure} name={lead} at={at} ordinary={ordinary} />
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

function LinkedResult({ id, summary, result, todo, warnings, status, onResult }: { id: string; summary?: string; result?: BotTeamItem; todo?: BotTodo; warnings: BotWorkWarning[]; status?: ReturnType<typeof taskTimelineStatus>; onResult: (id: string) => void }) {
  const [merge, setMerge] = useState<HelperTask['merge']>()
  const pending = todo?.kind === 'blocked_change'
  const warningRevision = warnings.map((item) => `${item.id}:${item.revision}`).join(',')
  useEffect(() => {
    if (!pending) return
    let live = true
    void helperApi.get(id).then((task) => { if (live) setMerge(task.merge) }, () => { if (live) setMerge(undefined) })
    return () => { live = false }
  }, [id, pending, result?.updated_at, warningRevision])
  const warning = pending && merge?.warning_id ? warnings.find((item) => item.id === merge.warning_id) : undefined
  return <article className="bc-card bc-message-card">
    <strong className="bc-inline"><Icon name="report-solid" size={16} />{result?.title || todo?.title || '成果'}</strong>
    {status ? (warning?.paths.length ? <PathListPopup data={warning} trigger={<button type="button" className="bc-fine bc-work-warning text-left"><TimelineStatus status={status} summary={summary} /> · {warning.path_count} 个文件</button>} />
      : <p className="bc-fine"><TimelineStatus status={status} summary={summary} /></p>) : summary && <p className="bc-fine bc-ell">{summary}</p>}
    {result?.file_count !== undefined && <ResultFileCount count={result.file_count} added={result.lines_added} removed={result.lines_removed} />}
    {(result || pending) && <div className="bc-actions"><span className="bc-grow" />
      <button type="button" className="bc-btn" onClick={() => onResult(id)}>详情</button></div>}
  </article>
}

function TimelineStatus({ status, summary, title }: { status: NonNullable<ReturnType<typeof taskTimelineStatus>>; summary?: string; title?: string }) {
  const { category, detail, icon, tip } = status
  const text = [title, category, detail !== category && detail, summary].filter(Boolean).join(' · ')
  return <span className={`bc-inline bc-work-status min-w-0${icon === 'failure' || detail === '冲突' ? ' bc-work-attention' : ''}`} data-task-category={category} data-tip={tip}>
    {icon === 'ring' ? <span className="bc-ring" aria-hidden="true" /> : <Icon name={icon} size={12} />}
    <span className="bc-ell">{text}</span>
    {category === '等你处理' && <span className="size-2 shrink-0 rounded-full bg-[var(--accent)]" aria-hidden="true" />}
  </span>
}

/** The finished part of an anchored task card: change count and details. */
function TaskDone({ id, result, onResult }: { id: string; result?: BotTeamItem; onResult: (id: string) => void }) {
  return <div className="bc-task-done">
    {result?.file_count !== undefined && <ResultFileCount count={result.file_count} added={result.lines_added} removed={result.lines_removed} />}
    <div className="bc-actions"><span className="bc-grow" />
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

export function BotTimelineMessage({ message, remote, sender, names, teamItem, result, cardTaskId, currentTaskId, grouped, answer, readOnly, todo, taskTodo, stopped, warnings = [], task, report, followUp, note, onLocate, onReply, onPlan, onApprove, onJump, supervisorMain, onResult, onAccess, resendRows, modelFailure, onRetryRelay, onModelSettings }: {
  message: Message; remote?: BotMessage; sender?: Bot; names?: Record<string, Bot>; teamItem?: TeamTask; result?: BotTeamItem; warnings?: BotWorkWarning[];
  resendRows?: RecipientRow[]; modelFailure?: ModelFailureLine;
  /** Retries the lead's failed turn on the moved copy, in the lead's conversation. */
  onModelSettings?: () => void;
  onRetryRelay?: (relay: BotRelay, turnNo: number) => Promise<void>;
  cardTaskId?: string; currentTaskId?: string;
  grouped: boolean; answer?: string; readOnly: boolean; todo?: BotTodo; stopped?: boolean;
  /** Live status and latest report for the task this delegate anchors. */
  task?: TeamTask; report?: BotMessage; taskTodo?: BotTodo;
  followUp?: TaskFollowUpRow; onLocate?: (id: string) => void;
  /** The supervisor's full handoff note, hidden as its own message; the row shows its summary. */
  note?: string;
  onReply?: (text: string) => Promise<unknown>; onPlan: (id: string) => void; onApprove: (plan: Plan) => Promise<void>;
  onJump?: (conversation: string, message: string) => void; supervisorMain?: string; onResult: (id: string) => void; onAccess?: (id: string) => void;
}) {
  const name = sender?.name ?? 'Sous'
  const row = { name, avatar: sender?.avatar, supervisor: sender?.kind === 'supervisor', grouped,
    agent: remote?.from.startsWith('agent:') ? teamItem?.helper ?? '' : undefined }
  const planId = todo?.action?.type === 'review_plan' ? todo.action.object_id : remote?.about.find((a) => a.type === 'plan')?.id
  const taskId = currentTaskId ?? botResultTaskId(remote, todo)
  const current = result ?? task
  const pendingTask = taskTodo ?? (!currentTaskId && (todo?.kind === 'blocked_change' || todo?.kind === 'blocked_work') ? todo : undefined)
  const repair = !!cardTaskId && !!currentTaskId && cardTaskId !== currentTaskId
  const reviewRetryRequested = useReviewRetryRequested(currentTaskId ?? taskId)
  const waitingForReview = reviewRetryRequested && !pendingTask && (current?.phase === 'merge_queued' || current?.phase === 'verifying')
  const status = taskTimelineStatus(current, pendingTask, repair)
  const cardStatus = status && waitingForReview ? { ...status, detail: '等待审查', tip: '等待审查' } : status
  const resultSummary = taskResultSummary(report ?? remote, cardStatus, pendingTask)
  const kind = followUp ? 'followup' : remote ? timelineKind(remote, todo) : message.role === 'user' ? 'user' : 'bubble'
  const recordedOutcome = remote?.expired_outcome
  const explicitlyStopped = stopped || remote?.closed_reason === 'stopped'
  const deadline = useDeadline(kind === 'ask' && !explicitlyStopped && !recordedOutcome ? todo?.deadline ?? remote?.deadline : undefined)
  const jump = remote?.handoff
  const receipts = remote?.receipts ?? []
  const eventRow = kind === 'event' || kind === 'handoff' || kind === 'followup'
  const summary = remote?.summary
  const incomingHandoff = !eventRow && !!jump?.by && !!jump.original_message_id
  let content: ReactNode
  if (incomingHandoff) {
    const original = jump.original_message_id!
    const label = <>↪ 主管 移交了你的原话{summary && <span className="bc-faint"> · {summary}</span>}</>
    content = <>
      {supervisorMain && onJump ? <Handoff jump={() => onJump(supervisorMain, original)}>{label}</Handoff> : <span className="bc-handoff bc-pill bc-ell">{label}</span>}
      <details className="bc-brief bc-fine"><summary>原话</summary><Markdown text={message.content} />
        {!!message.attachments?.length && <Attachments list={message.attachments} />}</details>
      {note && note !== summary && <details className="bc-tool-fold bc-fine"><summary>主管备注</summary><Fold text={note} /></details>}
      {receipts.map((receipt) => <Receipt key={receipt.recipient} receipt={receipt} names={names} many={receipts.length > 1} at={message.created_at} onLocate={onLocate} failure={modelFailure} />)}
    </>
  } else if (kind === 'followup' && followUp) {
    content = <EventLine><button type="button" className="bc-inline min-w-0" onClick={() => onLocate?.(followUp.anchor)}>
      <TimelineStatus title={followUp.title} status={followUp} summary={followUp.summary} />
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
    content = <BotMessageRow {...row}><LinkedResult key={taskId} id={taskId} summary={resultSummary} result={result} todo={pendingTask} warnings={warnings} status={cardStatus} onResult={onResult} /></BotMessageRow>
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
      {remote?.relay ? <RelayReceipt relay={remote.relay} names={names} at={message.created_at} onJump={onJump} onRetry={onRetryRelay} onModelSettings={onModelSettings} />
        : receipts.map((receipt) => <Receipt key={receipt.recipient} receipt={receipt} names={names} many={receipts.length > 1} at={message.created_at} resendRows={resendRows} onLocate={onLocate} failure={modelFailure} />)}
      {remote?.to.some((id) => id.startsWith('agent:')) && remote.copies.flatMap((id) => {
        const copy = id.startsWith('bot:') ? names?.[id.slice(4)] : undefined
        return copy ? [<div key={id} className="bc-receipt bc-fine">已抄送 {copy.name}</div>] : []
      })}
    </article>
  } else {
    const type = kind === 'delegate' ? { icon: 'forward', label: '委派' } : remote?.kind === 'report' ? { icon: 'report', label: '汇报' } : remote?.kind === 'info' ? { icon: 'info', label: '告知' } : undefined
    const target = remote?.to.find((id) => id.startsWith('agent:') || id.startsWith('bot:') || id.startsWith('helper:'))
    const recipient = target?.startsWith('bot:') ? names?.[target.slice(4)]?.name ?? target.slice(4)
      : target?.startsWith('helper:') ? target.slice(7) : task?.helper || result?.helper_id || target?.split(':')[1]
    const delegateTask = kind === 'delegate' ? taskOf(remote) : undefined
    const detailTask = taskId ?? delegateTask
    const delegateSummary = summary || result?.title || task?.title
    const brief = <><Markdown text={message.content} streaming={message.streaming} />
      {!!message.attachments?.length && <Attachments list={message.attachments} />}</>
    content = <BotBubble {...row} type={type} instruction={remote?.authority === 'instruction' ? clock(message.created_at) : undefined}>
      {kind === 'delegate' ? <div className="bc-delegate" data-task={delegateTask}>
        {(recipient || delegateSummary) && <strong className="bc-inline bc-aux"><Icon name="forward" size={14} /><span className="bc-ell">{recipient}
          {delegateSummary && <span className="bc-faint">{recipient && ' · '}{delegateSummary}</span>}</span></strong>}
        {cardStatus ? <p className="bc-fine"><TimelineStatus status={cardStatus} summary={resultSummary} /></p>
          : resultSummary && <p className="bc-fine bc-ell">{resultSummary}</p>}
        {remote?.quote && <blockquote><span className="bc-pill">原话</span><Markdown text={remote.quote.body} />
          {!!remote.quote.attachments.length && <Attachments list={remote.quote.attachments} />}</blockquote>}
        {summary ? <details className="bc-brief"><summary>说明</summary>{brief}</details> : brief}
        {(report || pendingTask || repair || cardStatus?.category === '完成') && detailTask && <TaskDone id={detailTask} result={result} onResult={onResult} />}
      </div> : <>
        {remote?.handoff?.original_message_id && remote.quote && <details className="bc-tool-fold bc-fine"><summary>原话</summary><Markdown text={remote.quote.body} />
          {!!remote.quote.attachments.length && <Attachments list={remote.quote.attachments} />}</details>}
        {brief}
      </>}
    </BotBubble>
  }
  return <Appear fresh={!message.streaming && message.created_at > Date.now() - 1500}>
    <div className={`bc-message-wrap bc-location-${eventRow || incomingHandoff ? 'event' : kind === 'user' ? 'user' : 'bot'}`} data-locate={message.id}
      data-task-card={kind === 'result' || kind === 'delegate' ? cardTaskId ?? taskId ?? taskOf(remote) : undefined}
      data-seq={message.seq || undefined} data-streaming={message.streaming ? '' : undefined} tabIndex={-1}>{content}</div>
  </Appear>
}
