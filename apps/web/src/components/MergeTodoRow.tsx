import { useRef, useState, type ReactNode } from 'react'
import type { BotTodo, BotMergeTodo } from '../lib/bot-api'
import { botSession } from '../lib/bot-session'
import { helperApi, type DeliveryAction } from '../lib/helper-tasks'
import { mergeReason } from '../lib/bot-work-view'
import { Ring } from './BotParts'
import { PathListPopup } from './BotWorkParts'
import RetryReviewAction, { useReviewRetryRequested } from './RetryReviewAction'
import { confirmAction } from './ConfirmAction'

export default function MergeTodoRow({ todo, candidate, children, onDetails }: {
  todo: BotTodo; candidate: BotMergeTodo; children: ReactNode; onDetails: (review?: boolean) => Promise<unknown>;
}) {
  const active = useRef(false)
  const [pending, setPending] = useState('')
  const [error, setError] = useState('')
  const { reason, revision, task_id: id, approval, approval_pin: pin } = candidate
  const approved = reason === 'needs_review' && approval && pin?.candidate_rev === revision
  const mergeLabel = useReviewRetryRequested(id) ? '确认合并' : '合并'
  const review = reason === 'needs_review'
  const reviewFailed = reason === 'review_failed'
  const refresh = () => { void botSession.todos(false, true).catch(() => {}) }
  async function run(label: string, apply: () => Promise<unknown>, confirmed = false) {
    if (active.current) return
    active.current = true
    setPending(label); setError('')
    try { await apply() }
    catch (e) {
      const message = (e as Error).message || '操作未完成，请重试。'
      setError(message)
      if (confirmed) throw new Error(message)
    }
    finally { active.current = false; setPending('') }
  }
  const mutate = (label: string, action: DeliveryAction) => run(label, async () => {
    try { await helperApi.deliveryAction(id, action, revision) }
    finally { refresh() }
  }, action === 'discard')
  const button = (label: string, action?: () => void, primary = false) => <button type="button"
    className={`bc-btn bc-todo-action${primary ? ' bc-primary' : ''}`} disabled={!!pending} onClick={action}>
    {pending === label && <Ring />}{label}
  </button>
  const detail = review ? '查看改动' : '查看详情'
  return <div className="bc-merge-todo" data-bot-row={todo.id} data-candidate-rev={revision} aria-busy={!!pending}>
    {children}
    {!review && reason && <p className="bc-fine bc-todo-reason">{mergeReason(reason)}{candidate.path_count > 0 && ` · ${candidate.path_count} 个文件`}</p>}
    <div className="bc-todo-actions">
      <RetryReviewAction candidate={candidate} row disabled={!!pending} />
      {reason === 'conflict' ? <>
        {button('交给负责人解决', () => void mutate('交给负责人解决', 'resolve_conflict'), true)}
        <PathListPopup data={{ paths: candidate.paths ?? [], path_count: candidate.path_count }}
          trigger={button('查看冲突', candidate.paths?.length ? undefined : () => void run('查看冲突', () => onDetails()))} />
      </> : reason === 'ref_moved' ? button('重排', () => void mutate('重排', 'requeue'), true) : <>
        {approved && button(mergeLabel, () => void run(mergeLabel, async () => {
          try { await helperApi.approveMerge(id, pin) }
          finally { refresh() }
        }), true)}
        {button(detail, () => void run(detail, () => onDetails(review || reviewFailed)), review && !approved)}
      </>}
      {button('丢弃', () => confirmAction('丢弃这次成果？', '这次成果不会合并，候选分支会保留。', '丢弃', () => mutate('丢弃', 'discard')))}
    </div>
    {error && <p className="bc-fine bc-todo-error" role="alert">{error}</p>}
  </div>
}
