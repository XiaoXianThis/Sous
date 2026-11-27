import { useEffect, useState, type ReactElement, type ReactNode } from 'react'
import type { BotDelivery, BotMachine, BotQuotaPool, BotTodo, BotWorkWarning } from '../lib/bot-api'
import { minutesLeft, queuePosition, quotaValue, timestamp, warningPaths, workStatus } from '../lib/bot-work-view'
import { taskTimelineStatus } from '../lib/bot-result'
import type { TeamTask } from '../lib/bot-scene'
import { clock, EventLine } from './BotParts'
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

type PhaseTask = Pick<TeamTask, 'state' | 'phase' | 'startedAt' | 'retryAt' | 'idleSince' | 'machineQueuePos' | 'mergeQueuePos' | 'hasTodo' | 'reasonCode'>
const phaseView = (task: PhaseTask, todo?: BotTodo) => taskTimelineStatus({ ...task, has_todo: task.hasTodo, reason_code: task.reasonCode }, todo, false)
const elapsed = (at: number | undefined, now: number) => timestamp(at) && at <= now ? Math.floor((now - at) / 60_000) : undefined

export function TaskPhase({ task, deadline, todo, hideUnknown, dot }: { task: PhaseTask; deadline?: number; todo?: BotTodo; hideUnknown?: boolean; dot?: boolean }) {
  const status = workStatus(task)
  const now = useNow(!!(task.startedAt || task.retryAt || deadline || task.idleSince))
  const view = phaseView(task, todo)
  if (!view || (!todo && !task.hasTodo && (!status || hideUnknown && status === 'unknown'))) return null
  const { category, detail, icon, tip } = view
  const remaining = minutesLeft(status === 'answer' ? deadline : task.retryAt, now)
  const spent = elapsed(status === 'idle' ? task.idleSince : task.startedAt, now)
  const rank = status === 'machine' ? queuePosition(task.machineQueuePos) : status === 'mergeQueue' ? queuePosition(task.mergeQueuePos) : undefined
  const suffix = !todo && !task.hasTodo && (status === 'quota' && remaining ? `${remaining} 分后` : status === 'answer' && remaining ? `${remaining} 分`
    : (status === 'running' || status === 'idle') && spent !== undefined ? `${spent} 分`
      : rank ? `${status === 'machine' ? '排' : '第'} ${rank}` : '')
  const text = [category, detail !== category && detail, suffix].filter(Boolean).join(' · ')
  return <span className={`bc-inline bc-work-status${icon === 'failure' || icon === 'alert' ? ' bc-work-attention' : ''}`}
    data-task-category={category} data-tip={tip}>
    {icon === 'ring' ? <span className="bc-ring shrink-0" aria-hidden="true" /> : <Icon name={icon} size={12} />}
    <span className="bc-ell">{text}</span>
    {dot && category === '等你处理' && <span className="size-2 shrink-0 rounded-full bg-[var(--accent)]" aria-hidden="true" />}
  </span>
}

export function workTip(task: TeamTask, pool?: BotQuotaPool, todo?: BotTodo) {
  const view = phaseView(task, todo)
  const name = task.helper ? `${task.helper} · ${task.title}` : task.title
  if (!view) return name
  return `${name} · ${view.tip}${workStatus(task) === 'quota' && pool && timestamp(task.retryAt) ? `：${pool.label}冷却到 ${clock(task.retryAt)}` : ''}`
}

export function QuotaTable({ pools, machine, children }: { pools: BotQuotaPool[]; machine?: BotMachine; children?: ReactNode }) {
  const now = useNow(pools.some((p) => p.state === 'cooldown' && timestamp(p.retry_at)))
  if (!pools.length && !children) return null
  const row = (key: string, label: string, used: number, limit: number, value: string, full: boolean, unavailable = false) => <div className="bc-quota bc-pool-row" key={key}>
    <span className="bc-aux bc-ell" data-tip={label}>{label}</span>
    {unavailable ? <span className="bc-meter" aria-hidden="true" /> : limit > 0
      ? <meter className="bc-meter" aria-label={label} value={Math.min(used, limit)} max={limit} data-full={full} /> : <span aria-hidden="true" />}
    <small className="bc-fine">{value}</small>
  </div>
  return <section aria-label="额度"><h3 className="bc-aux font-semibold">额度</h3>
    {pools.map((p) => row(p.id, p.label, p.active_leases, p.effective_limit, quotaValue(p, now), p.state === 'full', p.state === 'unavailable'))}
    {pools.length > 0 && machine && row('machine', '机器', machine.active_leases, machine.configured_slots, `${machine.active_leases}/${machine.configured_slots}`, machine.configured_slots > 0 && machine.active_leases >= machine.configured_slots)}
    {children}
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
