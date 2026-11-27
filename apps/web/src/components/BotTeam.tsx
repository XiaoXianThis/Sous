import { useRef, type ReactNode } from 'react'
import { isActive } from '../lib/runs'
import type { Overview } from '../lib/types'
import type { Bot, BotMachine, BotQuotaPool, BotTodo } from '../lib/bot-api'
import { pendingTaskTodos } from '../lib/bot-result'
import { statusCategory, statusCategoryOrder, workStatusOrder } from '../lib/bot-work-view'
import Icon from './Icon'
import { freeTeamSlots, helperLabel, type TeamTask } from '../lib/bot-scene'
import { BotAvatar, HelperAvatar, HelperStatus, IconButton } from './BotParts'
import { CollaborationQueueRows } from './BotCollaboration'
import { QuotaTable, TaskPhase, workTip } from './BotWorkParts'
import { Dialog, DialogContent, DialogTitle } from './ui/dialog'
import { Popover, PopoverContent, PopoverTrigger } from './ui/popover'

function quotaNodes(data: Overview | null) {
  return (data?.nodes ?? []).filter((node) => node.online && node.concurrency > 0)
}

export function QuotaRows({ data }: { data: Overview | null }) {
  const nodes = quotaNodes(data)
  if (!nodes.length) return <p className="bc-fine">暂无额度数据</p>
  return nodes.map((node) => {
    const used = data!.runs.filter((r) => r.node_id === node.id && isActive(r) && r.status === 'running' && !r.paused).length
    return <div className="bc-quota" key={node.id} data-tip={`${node.name} · ${used}/${node.concurrency}`}>
      <span className="bc-aux bc-ell">{node.name}</span>
      <meter className="bc-meter" aria-label={node.name} value={Math.min(used, node.concurrency)} max={node.concurrency} data-full={used >= node.concurrency} />
      <small className="bc-fine">{used}/{node.concurrency}</small>
    </div>
  })
}

function MiniScene({ name, supervisor, avatar, tasks, onOpen }: { name: string; supervisor: boolean; avatar?: Bot['avatar']; tasks: TeamTask[]; onOpen: () => void }) {
  return <button type="button" className="bc-mini-scene bc-card" aria-label="展开现场" title={[name, ...tasks.map(helperLabel)].join('、')} data-tip="展开现场" onClick={onOpen}>
    <svg viewBox="0 0 220 104" aria-hidden="true">
      <path d="M110 10L204 50 110 90 16 50Z" fill="var(--sunken)" stroke="var(--line)" />
      {tasks.slice(0, 6).map((task, i) => {
        const x = 65 + i % 3 * 36, y = (i % 3 === 1 ? 26 : 35) + (i >= 3 ? 20 : 0)
        return <rect key={task.id} x={x} y={y} width="18" height="18" rx="4.5" transform={`rotate(15 ${x + 9} ${y + 9})`} fill="var(--user-bubble)" stroke="var(--line-strong)" />
      })}
    </svg>
    <span className="bc-mini-bot"><BotAvatar name={name} supervisor={supervisor} avatar={avatar} /></span>
    <small className="bc-caption bc-fine">现场</small><span className="bc-expand"><Icon name="expand" size={16} /></span>
  </button>
}

export interface TeamLead {
  id: string
  name: string
  avatar?: Bot['avatar']
  running: number
  limit?: number
}

export interface TeamProps {
  name: string
  supervisor: boolean
  avatar?: Bot['avatar']
  tasks: TeamTask[]
  limit?: number
  data: Overview | null
  onClose: () => void
  onTask: (id: string) => void
  onNew?: () => void
  running?: number
  remote?: boolean
  pools?: BotQuotaPool[]
  machine?: BotMachine
  collaborationQueues?: { id: string; name: string; count: number }[]
  finished?: TeamTask[]
  todos?: BotTodo[]
  leads?: TeamLead[]
  onLead?: (id: string) => void
  onScene: () => void
  onProfile: () => void
}

export default function BotTeam({ phone, ...props }: TeamProps & { phone?: boolean }) {
  const { name, supervisor, tasks, limit, data, onClose, onTask, onNew, onScene, onProfile } = props
  const finishedTrigger = useRef<HTMLButtonElement>(null)
  const used = props.running ?? tasks.filter((t) => t.state === 'running').length
  const leadList = props.remote && supervisor
  const noExecution = props.remote && !supervisor && limit === 0
  const count = leadList || noExecution ? '' : limit === undefined ? used || '' : `${used}/${limit}`
  const title = phone ? <DialogTitle>团队</DialogTitle> : <h2>团队</h2>
  const askFor = (t: TeamTask) => props.todos?.find((todo) => todo.kind === 'ask' && todo.conversation_id === t.conversationId)
  const taskTodos = pendingTaskTodos(props.todos ?? [])
  const category = (t: TeamTask) => statusCategory(t.state, t.phase, t.hasTodo || taskTodos.has(t.id))
  const waitingForUser = (t: TeamTask) => category(t) === '等你处理'
  const sorted = [...tasks].sort((a, b) => statusCategoryOrder(category(a)) - statusCategoryOrder(category(b)) ||
    workStatusOrder(a, taskTodos.has(a.id) || !!a.hasTodo) - workStatusOrder(b, taskTodos.has(b.id) || !!b.hasTodo))
  const finished = props.finished?.filter((t) => category(t) === '完成' && t.conversationId) ?? []
  const working = sorted.filter((t) => category(t) !== '完成')
  const freeSlots = freeTeamSlots(limit, props.remote ? Math.max(used, working.length) : used)
  const newSlot = (n: number) => <button key={`empty-${n}`} type="button" className="bc-slot bc-empty" disabled={!onNew} onClick={onNew} aria-label={onNew ? '新建任务' : '空闲并发位'} data-tip={onNew ? '新建任务' : '空闲并发位'}><Icon name="plus" size={16} /></button>
  const taskSlot = (t: TeamTask) => <button type="button" key={t.id} className="bc-slot bc-card" aria-label={helperLabel(t)} data-task-slot={t.id}
    data-tip={props.remote ? workTip(t, props.pools?.find((p) => p.id === t.poolId), taskTodos.get(t.id)) : helperLabel(t)}
    data-waiting={props.remote && waitingForUser(t) ? '' : undefined} disabled={props.remote && !t.conversationId} onClick={() => onTask(t.id)}>
    <HelperAvatar name={t.helper} /><span className="bc-aux bc-ell">{helperLabel(t)}</span><small className="bc-fine bc-ell">
      {props.remote && (t.deliveryModes || t.agentId || t.phase || props.machine) ? <TaskPhase task={t} deadline={askFor(t)?.deadline} todo={taskTodos.get(t.id)} /> : <HelperStatus task={t} short />}
    </small>
  </button>
  const content: ReactNode = <>
    {phone && <span className="bc-grab" aria-hidden="true" />}
    <header className="bc-bar">{title}<small className="bc-fine bc-grow">{count}</small>
      <IconButton icon={phone ? 'x' : 'panel'} label={phone ? '关闭团队' : '收起团队'} onClick={onClose} />
    </header>
    <div className="bc-team-body bc-scroll">
      {!phone && <MiniScene name={name} supervisor={supervisor} avatar={props.avatar} tasks={tasks} onOpen={onScene} />}
      {leadList ? <section aria-labelledby="bc-team-leads">
        <h3 id="bc-team-leads" className="bc-aux font-semibold">负责人</h3>
        {props.leads?.map((lead) => <button key={lead.id} type="button" className="bc-lead-row" onClick={() => props.onLead?.(lead.id)}>
          <BotAvatar name={lead.name} avatar={lead.avatar} size="small-size" />
          <span className="bc-grow bc-ell">{lead.name}</span>
          {lead.running > 0 && <small className="bc-fine">◐ {lead.running}{lead.limit ? `/${lead.limit}` : ''}</small>}
        </button>)}
      </section> : noExecution ? <p className="bc-fine">这里不能执行任务，只能聊天和做方案</p> : <div className="bc-slots">
        {props.remote ? working.map(taskSlot) : tasks.filter((t) => t.state === 'running').map(taskSlot)}
        {Array.from({ length: freeSlots }, (_, i) => newSlot(i))}
        {!props.remote && tasks.filter((t) => t.state !== 'running').map(taskSlot)}
      </div>}
      {!leadList && finished.length > 0 && <Popover>
        <PopoverTrigger asChild><button ref={finishedTrigger} type="button" className="bc-inline bc-fine self-start"><Icon name="report-solid" size={12} />已完成 {finished.length}</button></PopoverTrigger>
        <PopoverContent align="start" className="bc-popup bc-scroll" aria-label="已完成"
          onOpenAutoFocus={(e) => { if (!finishedTrigger.current?.matches(':focus-visible')) e.preventDefault() }}>
          {finished.map(taskSlot)}
        </PopoverContent>
      </Popover>}
      {props.remote ? <QuotaTable pools={props.pools ?? []} machine={props.machine}>
        {props.collaborationQueues?.some(({ count }) => count > 0) ? <CollaborationQueueRows rows={props.collaborationQueues} /> : undefined}
      </QuotaTable>
        : quotaNodes(data).length > 0 && <section aria-label="额度"><h3 className="bc-aux font-semibold">额度</h3><QuotaRows data={data} /></section>}
      <button type="button" className="bc-card bc-profile-link bc-aux" onClick={onProfile}><Icon name="info" size={16} />话题 · 方案 · 记忆 · 权限</button>
    </div>
  </>
  return phone ? <Dialog open onOpenChange={(o) => !o && onClose()}><DialogContent overlay="backdrop bc-scrim" className="bc-dialog bc-team-sheet sheet">{content}</DialogContent></Dialog>
    : <aside className="bc-team" aria-label="团队">{content}</aside>
}
