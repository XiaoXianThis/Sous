import type { BotAgent, BotDelivery, BotMachine, BotQuotaPool, BotTaskStatus, BotWorkWarning } from './bot-api'

export const deliveryOrder = ['queue', 'piggyback', 'interrupt'] as const
export const deliveryModes = (input: unknown): BotDelivery[] => Array.isArray(input) ? deliveryOrder.filter((mode) => input.includes(mode)) : []

export function defaultDelivery(modes: readonly BotDelivery[]) {
  return modes.includes('piggyback') ? 'piggyback' : modes.includes('queue') ? 'queue' : modes[0]
}

export const runningRecipient = (state: string, phase?: string) => phase ? phase === 'prompting' : state === 'running'

export function writableAgent(agent: Pick<BotAgent, 'id' | 'state' | 'phase' | 'delivery_modes'> | undefined) {
  if (!agent?.id || !agent.state || ['stopped', 'ended', 'parked', 'done', 'merged', 'failed', 'blocked', 'interrupted', 'cancelled', 'discarded'].includes(agent.state)) return false
  const modes = deliveryModes(agent.delivery_modes)
  return runningRecipient(agent.state, agent.phase) ? modes.length > 0 : modes.includes('queue')
}

const count = (value: unknown): value is number => typeof value === 'number' && Number.isSafeInteger(value) && value >= 0
const nonempty = (value: unknown): value is string => typeof value === 'string' && value.length > 0
const positiveInteger = (value: unknown): value is number => count(value) && value > 0
export const timestamp = positiveInteger
export const queuePosition = (value: unknown) => positiveInteger(value) ? value : undefined

export function quotaPools(input: BotQuotaPool[] | undefined) {
  return Array.isArray(input) ? input.filter((p) => p && nonempty(p.id) && nonempty(p.label) && ['provider', 'account'].includes(p.source) &&
    [p.configured_limit, p.effective_limit, p.active_leases, p.waiting_count, p.config_version].every(count) && ['normal', 'full', 'cooldown', 'unavailable'].includes(p.state)) : []
}

export const machineQuota = (m?: BotMachine) => m && count(m.configured_slots) && count(m.active_leases) ? m : undefined

export function workWarnings(input: BotWorkWarning[] | undefined) {
  return Array.isArray(input) ? input.filter((w) => w && nonempty(w.id) && nonempty(w.project_id) && count(w.path_count) && count(w.revision) &&
    ['declared_overlap', 'observed_overlap', 'merge_conflict'].includes(w.kind) && ['active', 'resolved'].includes(w.state) &&
    Array.isArray(w.tasks) && w.tasks.length > 0 && w.tasks.every((t) => t && nonempty(t.task_id) && nonempty(t.title)) &&
    Array.isArray(w.paths) && w.paths.every(nonempty)) : []
}

export const minutesLeft = (end: number | undefined, now: number) => timestamp(end) && end > now ? Math.ceil((end - now) / 60_000) : undefined

export function quotaValue(pool: BotQuotaPool, now: number) {
  if (pool.state === 'unavailable') return '不可用'
  const retry = minutesLeft(pool.retry_at, now)
  const value = pool.state === 'full' ? `满${pool.waiting_count ? ` · 排 ${pool.waiting_count}` : ''}`
    : pool.state === 'cooldown' ? `冷却${retry ? ` ${retry} 分` : ''}`
    : pool.active_leases > 0 ? `${pool.active_leases}/${pool.effective_limit}` : '正常'
  return pool.effective_limit < pool.configured_limit ? `${value} · 已降到 ${pool.effective_limit}` : value
}

const phaseStatus = new Map([
  ['prompting', 'running'], ['waiting_machine', 'machine'], ['waiting_quota', 'quota'], ['waiting_answer', 'answer'],
  ['merge_queued', 'mergeQueue'], ['merging', 'merging'], ['merge_conflict', 'conflict'], ['delivery_blocked', 'blocked'], ['parked', 'parked'],
  ['preparing', 'preparing'], ['verifying', 'verifying'], ['recovering', 'recovering'], ['draining', 'draining'], ['idle', 'idle'],
] as const)

export function workStatus(task: Pick<BotAgent, 'state' | 'phase'>) {
  if (task.state === 'stopped' || task.state === 'cancelled') return 'stopped'
  if (task.state === 'merged' || task.state === 'discarded') return task.state
  if (nonempty(task.phase)) return phaseStatus.get(task.phase as Parameters<typeof phaseStatus.get>[0]) ?? 'unknown'
  if (task.state === 'done') return 'done'
  if (task.state === 'queued') return 'queued'
  if (task.state === 'waiting_deps') return 'dependencies'
  if (task.state === 'awaiting_confirm') return 'confirmation'
  if (task.state === 'failed' || task.state === 'blocked' || task.state === 'parked' || task.state === 'running') return task.state
  return nonempty(task.state) ? 'unknown' : undefined
}

export const workStatusView = {
  running: ['ring', '运行中'], machine: ['hourglass', '等机器'], quota: ['hourglass', '等额度'], answer: ['ask', '在等回答'],
  mergeQueue: ['hourglass', '排队合并'], merging: ['ring', '合并中'], conflict: ['alert', '冲突'], blocked: ['failure', '受阻'],
  failed: ['failure', '失败'], parked: ['stop', '已停放'], merged: ['report-solid', '已合并'],
  preparing: ['ring', '准备中'], verifying: ['ring', '检查中'], recovering: ['ring', '恢复中'], draining: ['ring', '正在停下'],
  queued: ['hourglass', '排队中'], dependencies: ['hourglass', '等依赖'], confirmation: ['hourglass', '待确认'],
  idle: ['circle', '空闲'], unknown: ['circle', '需要处理'],
  stopped: ['stop', '已叫停'], discarded: ['stop', '已丢弃'], done: ['report-solid', '执行结束'],
} as const

export function statusCategory(state: string, phase?: string, hasTodo = false) {
  if (hasTodo) return '等你处理'
  switch (workStatus({ state, phase })) {
    case 'stopped': case 'discarded': case 'merged': case 'done': return '完成'
    case 'failed': return '失败'
    case 'confirmation': case 'answer': case 'conflict': case 'blocked': case 'parked': case 'unknown': case undefined: return '等你处理'
    default: return '进行中'
  }
}

export type StatusCategory = ReturnType<typeof statusCategory>
const categoryOrder: readonly StatusCategory[] = ['等你处理', '失败', '进行中', '完成']
export const statusCategoryOrder = (category: StatusCategory) => categoryOrder.indexOf(category)

export function highestTaskCategory(tasks: readonly BotTaskStatus[] = []) {
  let highest: StatusCategory | undefined
  for (const task of tasks) {
    const category = statusCategory(task.state, task.phase, task.has_todo)
    if (!highest || statusCategoryOrder(category) < statusCategoryOrder(highest)) highest = category
  }
  return highest
}

export function workStatusOrder(task: Pick<BotAgent, 'state' | 'phase'>, needsUser: boolean) {
  if (needsUser) return 0
  switch (workStatus(task)) {
    case 'conflict': case 'blocked': case 'failed': return 1
    case 'running': case 'merging': case 'preparing': case 'verifying': case 'recovering': case 'draining': return 2
    case 'queued': case 'dependencies': case 'machine': case 'quota': case 'answer': case 'idle': return 3
    case 'mergeQueue': return 4
    case 'parked': return 6
    default: return 5
  }
}

const mergeReasons = new Map(Object.entries({
  review_failed: '未通过独立审查，候选已保留。',
  conflict: '合并有冲突', ref_moved: '主干刚变了，需重排', needs_review: '等待审查或确认',
  tracked_local_changes: '本地有未提交改动', untracked_local_path: '本地有未跟踪文件挡路', mixed_local_changes: '本地有改动和未跟踪文件',
  local_path_already_exists: '本地已有同名文件', original_changed: '原文件已被改过', writeback_not_confirmed: '写回结果未确认，分支已保留',
  recovery_evidence_incomplete: '重启后证据不全，分支已保留', verify_failed: '合并后检查没通过，等你处理',
  verify_unproven: '合并后检查没跑完，分支已保留',
}))

export const mergeReason = (reason: string) => mergeReasons.get(reason) ?? '需要处理'

export function warningPaths(warning: Pick<BotWorkWarning, 'paths' | 'path_count'>) {
  const paths = [...new Set(warning.paths)].slice(0, 100)
  return { paths, remaining: Math.max(0, warning.path_count - paths.length) }
}
