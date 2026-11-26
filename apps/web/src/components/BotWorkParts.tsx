import { useEffect, useState, type ReactElement } from 'react'
import type { BotDelivery, BotMachine, BotQuotaPool, BotWorkWarning } from '../lib/bot-api'
import { minutesLeft, queuePosition, quotaValue, timestamp, warningPaths, workStatus } from '../lib/bot-work-view'
import type { TeamTask } from '../lib/bot-scene'
import { clock, EventLine, Ring } from './BotParts'
import Icon from './Icon'
import { Popover, PopoverContent, PopoverTrigger } from './ui/popover'

const modes = {
  queue: ['排队', '等它这一轮做完再给'],
  piggyback: ['捎带', '下一次调用工具时塞给它'],
  interrupt: ['打断', '停下这一轮，马上给'],
} as const

export function DeliverySwitch({ available, value, onChange }: { available: BotDelivery[]; value?: BotDelivery; onChange: (mode: BotDelivery) => void }) {
  if (available.length < 2) return null
  return <div className="bc-segmented bc-delivery" role="group" aria-label="送达方式">
    {available.map((mode) => <button key={mode} type="button" aria-pressed={mode === value} data-tip={modes[mode][1]} onClick={() => onChange(mode)}>{modes[mode][0]}</button>)}
  </div>
}

function useNow(ticking: boolean) {
  const [now, setNow] = useState(Date.now)
  useEffect(() => {
    if (!ticking) return
    setNow(Date.now())
    const timer = setInterval(() => setNow(Date.now()), 60_000)
    return () => clearInterval(timer)
  }, [ticking])
  return now
}

export function useDeadline(at?: number) {
  const now = useNow(timestamp(at))
  const [expiredAt, setExpiredAt] = useState<number>()
  useEffect(() => {
    if (!timestamp(at)) return
    const wait = at - Date.now()
    if (wait <= 0 || wait > 2_147_483_647) return
    const timer = setTimeout(() => setExpiredAt(at), wait)
    return () => clearTimeout(timer)
  }, [at, now])
  const expired = timestamp(at) && (at === expiredAt || at <= Date.now())
  return { left: expired ? undefined : minutesLeft(at, now), expired }
}

const statuses = {
  running: ['ring', '运行中'], machine: ['hourglass', '等机器'], quota: ['hourglass', '等额度'], answer: ['ask', '在等回答'],
  mergeQueue: ['hourglass', '排队合并'], merging: ['ring', '合并中'], conflict: ['alert', '冲突'], blocked: ['failure', '受阻'],
  failed: ['failure', '失败'], parked: ['stop', '已停放'], merged: ['report-solid', '已合并'],
  preparing: ['ring', '准备中'], verifying: ['ring', '检查中'], recovering: ['ring', '恢复中'], draining: ['ring', '正在停下'],
  idle: ['circle', '空闲'], unknown: ['circle', '需要处理'],
  stopped: ['stop', '完成 · 已叫停'], discarded: ['stop', '完成 · 已丢弃'], done: ['report-solid', '完成'],
} as const

type PhaseTask = Pick<TeamTask, 'state' | 'phase' | 'startedAt' | 'retryAt' | 'idleSince' | 'machineQueuePos' | 'mergeQueuePos'>
const elapsed = (at: number | undefined, now: number) => timestamp(at) && at <= now ? Math.floor((now - at) / 60_000) : undefined

export function TaskPhase({ task, deadline, hideUnknown }: { task: PhaseTask; deadline?: number; hideUnknown?: boolean }) {
  const status = workStatus(task)
  const now = useNow(!!(task.startedAt || task.retryAt || deadline || task.idleSince))
  if (!status || (hideUnknown && status === 'unknown')) return null
  const [icon, label] = statuses[status]
  const remaining = minutesLeft(status === 'answer' ? deadline : task.retryAt, now)
  const spent = elapsed(status === 'idle' ? task.idleSince : task.startedAt, now)
  const rank = status === 'machine' ? queuePosition(task.machineQueuePos) : status === 'mergeQueue' ? queuePosition(task.mergeQueuePos) : undefined
  const text = status === 'quota' && remaining ? `${label} · ${remaining} 分后` : status === 'answer' && remaining ? `${label} · ${remaining} 分`
    : status === 'running' && spent !== undefined ? `${spent} 分` : status === 'idle' && spent !== undefined ? `${label} · ${spent} 分`
      : rank ? `${label} · ${status === 'machine' ? '排' : '第'} ${rank}` : label
  return <span className={`bc-inline bc-work-status ${['conflict', 'blocked', 'failed'].includes(status) ? 'bc-work-attention' : ''}`}
    data-tip={status === 'unknown' ? task.phase || task.state : undefined} aria-label={status === 'running' && text !== label ? `${label} · ${text}` : undefined}>
    {icon === 'ring' ? <Ring /> : <Icon name={icon} size={12} />}{text}
  </span>
}

export function workTip(task: TeamTask, pool?: BotQuotaPool) {
  const status = workStatus(task)
  const name = task.helper ? `${task.helper} · ${task.title}` : task.title
  if (!status) return name
  if (status === 'unknown') return task.phase || task.state
  const label = statuses[status][1]
  return `${name} · ${label}${status === 'quota' && pool && timestamp(task.retryAt) ? `：${pool.label}冷却到 ${clock(task.retryAt)}` : ''}`
}

export function QuotaTable({ pools, machine }: { pools: BotQuotaPool[]; machine?: BotMachine }) {
  const now = useNow(pools.some((p) => p.state === 'cooldown' && timestamp(p.retry_at)))
  if (!pools.length) return null
  const row = (key: string, label: string, used: number, limit: number, value: string, full: boolean, unavailable = false) => <div className="bc-quota bc-pool-row" key={key}>
    <span className="bc-aux bc-ell" data-tip={label}>{label}</span>
    {unavailable ? <span className="bc-meter" aria-hidden="true" /> : limit > 0
      ? <meter className="bc-meter" aria-label={label} value={Math.min(used, limit)} max={limit} data-full={full} /> : <span aria-hidden="true" />}
    <small className="bc-fine">{value}</small>
  </div>
  return <section aria-label="额度"><h3 className="bc-aux font-semibold">额度</h3>
    {pools.map((p) => row(p.id, p.label, p.active_leases, p.effective_limit, quotaValue(p, now), p.state === 'full', p.state === 'unavailable'))}
    {machine && row('machine', '机器', machine.active_leases, machine.configured_slots, `${machine.active_leases}/${machine.configured_slots}`, machine.configured_slots > 0 && machine.active_leases >= machine.configured_slots)}
  </section>
}

export function PathListPopup({ data, trigger }: { data: Pick<BotWorkWarning, 'paths' | 'path_count'>; trigger: ReactElement }) {
  const { paths, remaining } = warningPaths(data)
  if (!paths.length) return trigger
  return <Popover><PopoverTrigger asChild>{trigger}</PopoverTrigger>
    <PopoverContent side="top" align="start" className="bc-popup bc-work-paths" aria-label="文件">
      <h3 className="bc-aux font-semibold">{data.path_count} 个文件</h3>
      <ul className="bc-work-path-list bc-scroll" tabIndex={0} aria-label="文件路径">
        {paths.map((path) => <li key={path} className="bc-mono selectable" data-tip={path}><bdi dir="ltr">{path}</bdi></li>)}
      </ul>
      {remaining > 0 && <p className="bc-fine">另有 {remaining} 个</p>}
    </PopoverContent>
  </Popover>
}

export function WorkWarning({ warning, tasks }: { warning: BotWorkWarning; tasks: TeamTask[] }) {
  if (warning.state === 'resolved') return <EventLine>冲突预警已解除</EventLine>
  const names = warning.tasks.map((t) => {
    const helper = tasks.find((task) => task.id === t.task_id)?.helper
    return helper ? `${helper}·${t.title}` : t.title
  }).join(' ↔ ')
  const label = warning.path_count === 1 && warning.paths[0] ? warning.paths[0] : `${warning.path_count} 个文件`
  const text = <><Icon name="alert" size={12} /><span className="bc-ell">{label} · {names}</span></>
  if (!warning.paths.length) return <p className="bc-inline bc-fine bc-work-warning">{text}</p>
  return <PathListPopup data={warning} trigger={<button type="button" className="bc-inline bc-fine bc-work-warning" data-tip={`${label} · ${names}`}>{text}</button>} />
}
