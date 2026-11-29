// Helper tasks of the desktop's local workspace (GET /api/v1/auto-tasks…):
// one card per task in the chat, updated in place. Pure helpers first, then
// the store the cards read.
import { useEffect, useSyncExternalStore } from 'react'
import { ApiError, request } from './api'
import { notify } from './desktop-bridge'
import { conversationMuted } from './prefs'
import { mergeReason } from './bot-work-view'

export type HelperState =
  | 'awaiting_confirm' | 'waiting_deps' | 'queued' | 'running' | 'done' | 'failed'
  | 'blocked' | 'interrupted' | 'cancelled' | 'merged' | 'discarded'

export interface MergeSelection {
  // Older or incomplete projections may omit this opaque server token.
  approval_version?: string
  candidate_rev: number
  candidate_oid?: string | null
  candidate_tree_oid?: string | null
  target_oid?: string | null
  manifest_digest?: string | null
}

export interface MergeReviewRefresh {
  candidate_rev: number
  manifest_digest: string
  invalidation_generation: string
}

export interface HelperTask {
  id: string
  project_id: string
  thread_id: string
  topic_id: string
  plan_id?: string
  kind: string
  title: string
  state: HelperState | string
  phase?: string
  follows?: string
  merge?: { state: string; candidate_rev: number; target_branch?: string; branch_ref?: string; continuation_task_id?: string; blocked_code?: string; warning_id?: string; review_reason?: string; approval?: MergeSelection; review_refresh?: MergeReviewRefresh; review_refresh_pending?: string }
  summary?: string
  transcript_tail?: string
  branch?: string
  changes: number
  verify_exit: number
  helper: string
  depends_on?: string[]
  created_at: number
  updated_at: number
}

export interface ReviewRetryPin {
  candidate_rev: number
  candidate_oid: string
  failure_generation: number
}

export type DeliveryAction = 'resolve_conflict' | 'requeue' | 'discard'

export type HelperAction = 'confirm' | 'cancel' | 'merge' | 'discard' | 'undo'

export const stateText: Record<HelperState, string> = {
  awaiting_confirm: '待你确认',
  waiting_deps: '等待前序',
  queued: '排队中',
  running: '进行中',
  done: '已完成',
  failed: '失败',
  blocked: '受阻',
  interrupted: '已中断',
  cancelled: '已取消',
  merged: '已合并',
  discarded: '已丢弃',
}

const tones: Record<HelperState, string> = {
  awaiting_confirm: 'warning', waiting_deps: 'neutral', queued: 'neutral', running: 'accent', done: 'success',
  failed: 'danger', blocked: 'warning', interrupted: 'warning', cancelled: 'neutral', merged: 'success', discarded: 'neutral',
}

export const helperStateText = (s: string) => stateText[s as HelperState] ?? s
export const helperTone = (s: string) => tones[s as HelperState] ?? 'neutral'

export function mergeStateStatus(merge: { state: string; target_branch?: string; blocked_code?: string }) {
  switch (merge.state) {
    case 'branch_intended':
    case 'queued': return { text: '排队合并' }
    case 'reviewing': return { text: '等待审查' }
    case 'apply_intended': return { text: '合并中' }
    case 'uncertain': return { text: '写回结果未确认，分支已保留' }
    case 'blocked': return { text: merge.blocked_code ? mergeReason(merge.blocked_code) : '受阻' }
    case 'conflict': return { text: '合并有冲突' }
    case 'merged': return { text: merge.target_branch ? `已合并到 ${merge.target_branch}` : '已合并' }
    case 'rejected': return { text: '已放弃合并' }
    case 'superseded': return { text: '已被新的结果替代' }
    default: return { text: '需要处理', tip: merge.state }
  }
}

/** Still going: counts toward "Sous 正在处理 N 件事". */
export const isActive = (s: string) => s === 'running' || s === 'queued' || s === 'waiting_deps'

/** The buttons a card offers in each state, in order. */
export function actionsFor(t: Pick<HelperTask, 'state' | 'changes'>): HelperAction[] {
  switch (t.state) {
    case 'awaiting_confirm': return ['confirm', 'cancel']
    case 'waiting_deps':
    case 'queued':
    case 'running': return ['cancel']
    case 'done': return t.changes > 0 ? ['merge', 'discard'] : ['discard']
    case 'blocked':
    case 'failed':
    case 'interrupted': return t.changes > 0 ? ['discard'] : []
    case 'merged': return ['undo']
    default: return []
  }
}

export const actionText: Record<HelperAction, string> = {
  confirm: '确认开始',
  cancel: '停止',
  merge: '合并到项目',
  discard: '丢弃',
  undo: '撤销应用',
}

/** Times may come in seconds or milliseconds. */
export const toMs = (v: number) => (v > 0 && v < 1e12 ? v * 1000 : v)

/** Elapsed time in words: "12 分钟", "1 小时 5 分钟". `to` defaults to now for running tasks. */
export function elapsed(t: Pick<HelperTask, 'state' | 'created_at' | 'updated_at'>, now = Date.now()): string {
  const end = isActive(t.state) || t.state === 'awaiting_confirm' ? now : toMs(t.updated_at)
  const ms = Math.max(0, end - toMs(t.created_at))
  const min = Math.floor(ms / 60000)
  if (min < 1) return '不到 1 分钟'
  if (min < 60) return `${min} 分钟`
  const h = Math.floor(min / 60)
  return min % 60 ? `${h} 小时 ${min % 60} 分钟` : `${h} 小时`
}

/** Text for a failed card action, with the next step. */
export function actionError(e: unknown, action: HelperAction): string {
  if (e instanceof ApiError) {
    if (e.code === 'conflict') return '合并时有冲突：项目里有改动和这次成果冲突。可以让 Sous 重新处理，或先整理项目里的改动。'
    if (e.status === 404) return '这个操作暂不可用，请更新 Sous 后再试。'
    if (e.message && e.status < 500) return e.message
  }
  return `${actionText[action]}没有完成，请稍后再试。`
}

// --- API -------------------------------------------------------------------

export const helperApi = {
  list: (projectId = '') =>
    request<{ tasks: HelperTask[] }>('GET', `/api/v1/auto-tasks?${new URLSearchParams({ ...(projectId && { project: projectId }), active: '1' })}`),
  get: (id: string) => request<HelperTask>('GET', `/api/v1/auto-tasks/${encodeURIComponent(id)}`),
  act: (id: string, action: HelperAction) => request<{ task: HelperTask }>('POST', `/api/v1/auto-tasks/${encodeURIComponent(id)}/${action}`, {}),
  deliveryAction: (id: string, action: DeliveryAction, candidate_rev: number) =>
    request<{ seq: number }>('POST', `/api/v1/auto-tasks/${encodeURIComponent(id)}/delivery-action`, { action, candidate_rev }),
  retryReview: (id: string, { candidate_rev, candidate_oid, failure_generation }: ReviewRetryPin) =>
    request<{ seq: number }>('POST', `/api/v1/auto-tasks/${encodeURIComponent(id)}/delivery-action`, { action: 'retry_review', candidate_rev, candidate_oid, failure_generation }),
  refreshReview: (id: string, { candidate_rev, manifest_digest, invalidation_generation }: MergeReviewRefresh) =>
    request<{ seq: number }>('POST', `/api/v1/auto-tasks/${encodeURIComponent(id)}/delivery-action`, {
      action: 'refresh_review', candidate_rev, manifest_digest, invalidation_generation,
    }),
  approveMerge: (id: string, approval: MergeSelection & { approval_version: string }) =>
    request<{ approval_id: string; seq: number }>('POST', `/api/v1/auto-tasks/${encodeURIComponent(id)}/merge`, approval),
}

// --- Store -----------------------------------------------------------------

interface HelperStore {
  tasks: Record<string, HelperTask>
  /** The Hub has no helper-task routes (404): cards fall back to report text. */
  unavailable: boolean
  /** Ids that answered 404, so they are not asked again. */
  missing: Record<string, true>
}

const store: HelperStore = { tasks: {}, unavailable: false, missing: {} }
let version = 0
const listeners = new Set<() => void>()
function emit() {
  version++
  for (const l of listeners) l()
}

export function useHelpers(): HelperStore {
  useSyncExternalStore((l) => { listeners.add(l); return () => listeners.delete(l) }, () => version)
  return store
}

const candidateActions = new Map<string, symbol>()
const candidateKey = (id: string, revision: number) => JSON.stringify([id, revision])

export function useCandidateActionPending(id: string, revision: number | undefined) {
  return useSyncExternalStore(
    (listener) => { listeners.add(listener); return () => listeners.delete(listener) },
    () => revision !== undefined && candidateActions.has(candidateKey(id, revision)),
  )
}

/** Reserve synchronously so concurrent clicks cannot submit competing candidate mutations. */
export function lockCandidateAction(id: string, revision: number) {
  const key = candidateKey(id, revision)
  if (candidateActions.has(key)) return undefined
  const owner = Symbol()
  candidateActions.set(key, owner)
  emit()
  return () => {
    if (candidateActions.get(key) !== owner) return
    candidateActions.delete(key)
    emit()
  }
}

export function helperState(): HelperStore {
  return store
}

/** Stores a fresh view of a task and notifies when it just failed. */
export function putHelper(t: HelperTask) {
  const before = store.tasks[t.id]
  store.tasks[t.id] = t
  if (before && before.state !== t.state && t.state === 'failed' && !conversationMuted(t.project_id === 'misc' ? '' : t.project_id)) {
    notify('failed', `任务失败：${t.title}`, t.summary || '打开 Sous 查看原因。', `task-${t.id}`)
  }
}

let listing: Promise<void> | null = null
/** Loads the active tasks; a 404 marks the feature unavailable. */
export function loadHelpers(): Promise<void> {
  if (store.unavailable) return Promise.resolve()
  listing ??= helperApi.list()
    .then(({ tasks }) => {
      for (const t of tasks ?? []) putHelper(t)
      emit()
    })
    .catch((e) => {
      if (e instanceof ApiError && e.status === 404) {
        store.unavailable = true
        emit()
      }
    })
    .finally(() => (listing = null))
  return listing
}

const fetching = new Map<string, Promise<void>>()

/** Reads the task without falling back to cached data on failure. */
export async function refreshHelper(id: string) {
  const task = await helperApi.get(id)
  putHelper(task); emit()
  return task
}

/** Loads one task (a report named it). */
export function loadHelper(id: string): Promise<void> {
  if (store.missing[id]) return Promise.resolve()
  const pending = fetching.get(id)
  if (pending) return pending
  const p = refreshHelper(id)
    .then(() => {})
    .catch((e) => {
      if (e instanceof ApiError && e.status === 404) { store.missing[id] = true; emit() }
    })
    .finally(() => fetching.delete(id))
  fetching.set(id, p)
  return p
}

/** Runs a card action and stores the task it returns. */
export async function actOnHelper(id: string, action: HelperAction): Promise<void> {
  const r = await helperApi.act(id, action)
  if (r?.task) {
    putHelper(r.task)
    emit()
  } else void loadHelper(id)
}

/** Drops everything (logout, tests). */
export function resetHelpers() {
  candidateActions.clear()
  store.tasks = {}
  store.unavailable = false
  store.missing = {}
  emit()
}

/**
 * Keeps the helper tasks fresh while a chat shows: reloads when `rev` changes
 * (task events, new reports), asks for reported ids it does not have, and
 * polls every 15 s while any task is still going.
 */
export function useHelperSync(reported: string[], rev: number, enabled = true) {
  const s = useHelpers()
  const key = reported.join(',')
  useEffect(() => {
    if (!enabled) return
    const t = setTimeout(() => {
      void loadHelpers()
      for (const id of key ? key.split(',') : []) {
        const known = store.tasks[id]
        if (!known || isActive(known.state) || known.state === 'awaiting_confirm') void loadHelper(id)
      }
    }, 120)
    return () => clearTimeout(t)
  }, [key, rev, enabled])
  const busy = Object.values(s.tasks).some((t) => isActive(t.state))
  useEffect(() => {
    if (!enabled || !busy || s.unavailable) return
    const timer = setInterval(() => {
      if (typeof document !== 'undefined' && document.hidden) return
      void loadHelpers()
      for (const t of Object.values(store.tasks)) if (isActive(t.state)) void loadHelper(t.id)
    }, 15000)
    return () => clearInterval(timer)
  }, [busy, s.unavailable, enabled])
}
