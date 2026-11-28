import type { BotMessage, BotTeamItem, BotTodo } from './bot-api'
import { mergeReason, statusCategory, workStatus, workStatusView } from './bot-work-view'

const mergeTask = (todo?: BotTodo) => todo?.kind === 'blocked_change'
  ? todo.merge_todo?.task_id || (todo.action?.type === 'review_change' ? todo.action.object_id : todo.source_id) : undefined

export function botResultTaskId(message?: BotMessage, todo?: BotTodo): string | undefined {
  const pending = mergeTask(todo)
  if (pending) return pending
  if (message?.kind === 'report' || (message?.from === 'system' && message.kind === 'info' && message.presentation === 'todo')) return taskOf(message)
}

export const taskOf = (message?: BotMessage) => message?.about.find((item) => item.type === 'task')?.id
const cardTask = (message?: BotMessage, todo?: BotTodo) => botResultTaskId(message, todo) ?? (message?.kind === 'delegate' ? taskOf(message) : undefined)
const sameTask = (id: string) => id

type LinkedTask = Pick<BotTeamItem, 'task_id' | 'follows' | 'updated_at'>

/** Follow-ups have their own task state, but share the root task’s card. */
export function linkedTaskCards(items: LinkedTask[]) {
  const previous = new Map(items.flatMap((item) => item.follows ? [[item.task_id, item.follows] as const] : []))
  const following = new Map<string, LinkedTask>()
  for (const item of items) {
    if (!item.follows) continue
    const other = following.get(item.follows)
    if (!other || item.updated_at > other.updated_at || (item.updated_at === other.updated_at && item.task_id > other.task_id)) {
      following.set(item.follows, item)
    }
  }
  function walk(start: string, next: (id: string) => string | undefined) {
    const seen = new Set<string>()
    let id: string | undefined = start
    while (id && !seen.has(id)) {
      seen.add(id)
      const step = next(id)
      if (!step) return id
      id = step
    }
    return start
  }
  const root = (id: string) => walk(id, (item) => previous.get(item))
  const current = (id: string) => walk(root(id), (item) => following.get(item)?.task_id)
  return { root, current }
}

/** Each task chain has one card, on its first loaded delegate, result or delivery todo. */
export function taskAnchors(messages: BotMessage[], root = sameTask, todos?: Map<string, BotTodo>) {
  const anchors = new Map<string, string>()
  for (const m of messages) {
    const id = cardTask(m, todos?.get(m.id))
    if (!id) continue
    const key = root(id)
    if (!anchors.has(key)) anchors.set(key, m.id)
  }
  return anchors
}

/** The anchor to locate when this message is a later card about an anchored task. */
export function taskFollowUp(message: BotMessage | undefined, anchors: Map<string, string>, root = sameTask, todo?: BotTodo) {
  const id = cardTask(message, todo)
  const anchor = id && anchors.get(root(id))
  return anchor && anchor !== message?.id ? anchor : undefined
}

export function pendingTaskTodos(todos: BotTodo[]) {
  const byTask = new Map<string, BotTodo>()
  for (const todo of todos) {
    const work = todo.kind === 'blocked_work' && (todo.action?.kind === 'retry_install'
      ? todo.action.type === 'open_task' && todo.action.object_id : todo.source_id)
    const id = mergeTask(todo) ?? (work || undefined)
    if (id && (!byTask.has(id) || todo.kind === 'blocked_change')) byTask.set(id, todo)
  }
  return byTask
}

const approvedReview = '审查已通过，等你确认合并'
const pendingReview = '等待审查'

export function taskTimelineStatus(item: { state: string; phase?: string; reason_code?: string; has_todo?: boolean } | undefined, todo: BotTodo | undefined, repair: boolean) {
  if (!item && !todo) return
  const category = statusCategory(item?.state ?? '', item?.phase, !!todo || item?.has_todo)
  const status = workStatus(item ?? { state: '' }) ?? 'unknown'
  const [icon, label] = workStatusView[status]
  if (todo?.kind === 'blocked_change') {
    const candidate = todo.merge_todo
    const reason = candidate?.reason || todo.reason_code || 'needs_review'
    let detail = mergeReason(reason)
    if (reason === 'needs_review') {
      if (candidate?.approval) detail = approvedReview
      else if (candidate?.review_status === 'pending') detail = pendingReview
      else if (candidate?.review_status === 'changed') detail = '候选已更新，需要重新审查'
    }
    return { category, detail, icon: reason === 'needs_review' ? 'hourglass' : 'alert', tip: detail }
  }
  if (todo?.kind === 'blocked_work') return { category, detail: '受阻', icon: 'failure', tip: todo.title || '受阻' }
  if (item?.has_todo && status !== 'blocked' && status !== 'conflict') return { category, detail: '需要处理', icon: 'circle', tip: '有待处理的任务事项' }
  const detail = item?.state === 'done' && item.phase === 'verifying' ? pendingReview
    : repair && category === '进行中' ? '解决冲突' : label
  return { category, detail, icon, tip: status === 'unknown' ? item?.phase || item?.state || detail : [detail, item?.reason_code].filter(Boolean).join(' · ') }
}

type FollowUpStatus = NonNullable<ReturnType<typeof taskTimelineStatus>>
export type TaskFollowUpRow = FollowUpStatus & { anchor: string; summary?: string }
type FollowUpGroup = { root: string; messages: BotMessage[]; recorded?: FollowUpStatus }

function recordedTaskStatus(message: BotMessage, item?: BotTeamItem): FollowUpStatus | undefined {
  if (message.kind !== 'report' || message.from !== 'system' || message.legacy || !message.report_kind || !message.report_state) return
  const { report_kind: kind, report_state: state } = message
  if ((kind === 'approval' || kind === 'result') && state === 'review_required') {
    const detail = kind === 'approval' ? approvedReview : pendingReview
    return { category: statusCategory(state, undefined, true), detail, icon: 'hourglass', tip: detail }
  }
  if ((kind === 'delivery' && state === 'merged') || (kind === 'status' && ['blocked', 'failed', 'interrupted', 'cancelled', 'discarded'].includes(state)) ||
    (kind === 'result' && state === 'done' && item?.file_count === 0)) {
    return taskTimelineStatus({ state }, undefined, false)
  }
  // A verified execution with changes can also report `done` before merge.
  // Neither that code alone nor the report body proves historical completion.
}

export function taskResultSummary(message?: BotMessage, status?: FollowUpStatus, todo?: BotTodo) {
  if (message?.kind !== 'report' || (message.report_kind !== undefined && message.report_kind !== 'result')) return
  const summary = message.result_summary?.trim()
  if (summary && summary !== status?.category && summary !== status?.detail && summary !== todo?.title?.trim()) return summary
}

/** Historical transitions come only from typed server reports; the newest group uses current team/todo state. */
export function projectTaskFollowUps(messages: BotMessage[], anchors: Map<string, string>, chains: ReturnType<typeof linkedTaskCards>,
  items: BotTeamItem[], todos: Map<string, BotTodo>, byMessage: Map<string, BotTodo>, separators: Set<string>, partMarkers: ReadonlyMap<number, unknown>) {
  const team = new Map(items.map((item) => [item.task_id, item]))
  const groups: FollowUpGroup[] = []
  const latest = new Map<string, FollowUpGroup>()
  const states = new Map<string, FollowUpStatus>()
  let adjacent: FollowUpGroup | undefined
  for (const message of messages) {
    if (partMarkers.has(message.seq)) adjacent = undefined
    const id = cardTask(message, byMessage.get(message.id))
    const root = id && chains.root(id)
    const anchor = root && anchors.get(root)
    if (!id || !root || !anchor) { adjacent = undefined; continue }
    const recorded = recordedTaskStatus(message, team.get(id))
    if (anchor === message.id) {
      if (recorded) states.set(root, recorded)
      adjacent = undefined
      continue
    }
    const group = adjacent?.root === root ? adjacent : { root, messages: [] }
    if (group !== adjacent) { groups.push(group); latest.set(root, group) }
    group.messages.push(message)
    if (recorded) group.recorded = recorded
    adjacent = separators.has(message.id) ? undefined : group
  }

  const rows = new Map<string, TaskFollowUpRow>()
  for (const group of groups) {
    const { root, recorded } = group
    const anchor = anchors.get(root)!
    const isLatest = latest.get(root) === group
    const id = chains.current(root)
    const todo = isLatest ? todos.get(id) : undefined
    const status = isLatest ? taskTimelineStatus(team.get(id), todo, root !== id) : recorded
    if (!status) continue
    const before = states.get(root)
    if (before?.category === status.category && before.detail === status.detail) continue
    const summaryOf = (message: BotMessage) => taskResultSummary(message, status, todo ?? todos.get(taskOf(message) ?? ''))
    // An untyped, summary-less historical completion does not prove a change.
    if (!before && !recorded && status.category === '完成' && !group.messages.some(summaryOf)) continue
    const message = group.messages.at(-1)!
    rows.set(message.id, { ...status, anchor, summary: summaryOf(message) })
    states.set(root, status)
  }
  return { rows }
}

/** A handoff note reaches the lead as its own message; the handoff row already shows it. */
export function withoutShownHandoffNotes(messages: BotMessage[]) {
  const shown = new Set(messages.flatMap((m) => m.handoff && m.note_id ? [m.note_id] : []))
  return shown.size ? messages.filter((m) => !shown.has(m.id)) : messages
}

export function latestTaskReport(messages: BotMessage[], id: string) {
  let latest: BotMessage | undefined
  for (let i = messages.length - 1; i >= 0; i--) {
    const message = messages[i]
    if (message.kind !== 'report' || taskOf(message) !== id) continue
    if (taskResultSummary(message)) return message
    latest ??= message
  }
  return latest
}

type Line = ['context' | 'removed' | 'added', string]

/** Compare the bounded text previews, keeping unchanged boundaries cheap. */
export function diffLines(before: string, after: string): Line[] {
  const a = before ? before.split('\n') : []
  const b = after ? after.split('\n') : []
  let from = 0, ai = a.length, bi = b.length
  while (from < ai && from < bi && a[from] === b[from]) from++
  while (ai > from && bi > from && a[ai - 1] === b[bi - 1]) { ai--; bi-- }
  const result: Line[] = a.slice(0, from).map((line) => ['context', line])
  const na = ai - from, nb = bi - from
  if (na * nb <= 200_000 && na && nb) {
    const width = nb + 1
    const lcs = new Uint32Array((na + 1) * width)
    for (let i = na - 1; i >= 0; i--) for (let j = nb - 1; j >= 0; j--) {
      const at = i * width + j
      lcs[at] = a[from + i] === b[from + j] ? 1 + lcs[at + width + 1] : Math.max(lcs[at + width], lcs[at + 1])
    }
    let i = 0, j = 0
    while (i < na || j < nb) {
      if (i < na && j < nb && a[from + i] === b[from + j]) {
        result.push(['context', a[from + i++]])
        j++
      } else if (i < na && (j === nb || lcs[(i + 1) * width + j] >= lcs[i * width + j + 1])) result.push(['removed', a[from + i++]])
      else result.push(['added', b[from + j++]])
    }
  } else {
    for (const line of a.slice(from, ai)) result.push(['removed', line])
    for (const line of b.slice(from, bi)) result.push(['added', line])
  }
  for (const line of a.slice(ai)) result.push(['context', line])
  return result
}
