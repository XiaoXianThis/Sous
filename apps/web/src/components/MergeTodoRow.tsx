import { useRef, useState, type ReactNode } from 'react'
import type { BotTodo, BotMergeTodo } from '../lib/bot-api'
import { botSession } from '../lib/bot-session'
import { helperApi, lockCandidateAction, useCandidateActionPending, type DeliveryAction } from '../lib/helper-tasks'
import { mergeReason } from '../lib/bot-work-view'
import { Ring } from './BotParts'
import { PathListPopup } from './BotWorkParts'
import RetryReviewAction, { useCandidateMutation, useReviewRetryRequested } from './RetryReviewAction'
import { confirmAction } from './ConfirmAction'

export default function MergeTodoRow({ todo, candidate, children, onDetails, onCorrect }: {
  todo: BotTodo; candidate: BotMergeTodo; children: ReactNode; onDetails: (review?: boolean) => Promise<unknown>; onCorrect?: () => void;
}) {
  const reading = useRef(false)
  const [pendingDetail, setPendingDetail] = useState('')
  const [pending, setPending] = useState('')
  const [error, setError] = useState('')
  const [reasonExpanded, setReasonExpanded] = useState(false)
  const { reason, revision, task_id: id, approval, approval_pin: pin } = candidate
  const mutation = useCandidateMutation(id, revision)
  const approved = reason === 'needs_review' && approval && pin?.candidate_rev === revision && !!pin.approval_version
  const mergeLabel = useReviewRetryRequested(id) ? '确认合并' : '合并'
  const review = reason === 'needs_review'
  const reviewFailed = reason === 'review_failed'
  const reviewReason = candidate.review_reason?.trim() || '审查未提供具体原因。'
  const firstSentence = reviewReason.match(/^.*?(?:[。！？!?]|\.(?=\s|$)|\n|$)/u)?.[0].trim() || reviewReason
  const letters = Array.from(firstSentence)
  const shortReason = letters.length > 80 ? `${letters.slice(0, 79).join('')}…` : firstSentence
  async function modify(label: string, apply: () => Promise<unknown>, confirmed = false) {
    const release = mutation.acquire()
    if (!release) {
      if (confirmed) throw new Error('候选操作正在提交，请稍后再试。')
      return
    }
    setPending(label); setError('')
    try { await apply() }
    catch (e) {
      const message = (e as Error).message || '操作未完成，请重试。'
      setError(message)
      if (confirmed) throw new Error(message)
    }
    finally {
      try { await botSession.todos(false, true).catch(() => {}) }
      finally { release(); setPending('') }
    }
  }
  const mutate = (label: string, action: DeliveryAction) =>
    modify(label, () => helperApi.deliveryAction(id, action, revision), action === 'discard')
  const button = (label: string, action?: () => void, primary = false, changesCandidate = false) => <button type="button"
    className={`bc-btn bc-todo-action${primary ? ' bc-primary' : ''}`} disabled={changesCandidate ? mutation.inFlight : pendingDetail === label} onClick={action}>
    {(pending === label || pendingDetail === label) && <Ring />}{label}
  </button>
  async function read(label: string, review?: boolean) {
    if (reading.current) return
    reading.current = true
    setPendingDetail(label); setError('')
    try { await onDetails(review) }
    catch (e) { setError((e as Error).message || '操作未完成，请重试。') }
    finally { reading.current = false; setPendingDetail('') }
  }
  const detail = review ? '查看改动' : '查看详情'
  return <div className="bc-merge-todo" data-bot-row={todo.id} data-candidate-rev={revision} aria-busy={!!(pending || pendingDetail || mutation.inFlight)}>
    {children}
    {reviewFailed && (shortReason === reviewReason
      ? <p className="bc-fine bc-todo-reason break-words selectable">{reviewReason}</p>
      : <details className="bc-tool-fold bc-fine bc-todo-reason" onToggle={e => setReasonExpanded(e.currentTarget.open)}>
        <summary className="whitespace-pre-wrap break-words selectable">{reasonExpanded ? reviewReason : shortReason}</summary>
      </details>)}
    {!review && !reviewFailed && reason && <p className="bc-fine bc-todo-reason">{mergeReason(reason)}{candidate.path_count > 0 && ` · ${candidate.path_count} 个文件`}</p>}
    <div className="bc-todo-actions">
      {reviewFailed && onCorrect && button('修正', onCorrect, true)}
      <RetryReviewAction candidate={candidate} row />
      {reason === 'conflict' ? <>
        {button('交给负责人解决', () => void mutate('交给负责人解决', 'resolve_conflict'), true, true)}
        <PathListPopup data={{ paths: candidate.paths ?? [], path_count: candidate.path_count }}
          trigger={button('查看冲突', candidate.paths?.length ? undefined : () => void read('查看冲突'))} />
      </> : reason === 'ref_moved' ? button('重排', () => void mutate('重排', 'requeue'), true, true) : <>
        {approved && button(mergeLabel, () => void read(mergeLabel, true), true, true)}
        {button(detail, () => void read(detail, review || reviewFailed), review && !approved)}
      </>}
      {button('丢弃', () => confirmAction('丢弃这次成果？', '这次成果不会合并，候选分支会保留。', '丢弃', () => mutate('丢弃', 'discard')), false, true)}
    </div>
    {error && <p className="bc-fine bc-todo-error" role="alert">{error}</p>}
  </div>
}
