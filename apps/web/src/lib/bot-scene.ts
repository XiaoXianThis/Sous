import { type HelperTask } from './helper-tasks'
import type { Bot, BotConversation, BotDelivery, BotTeamItem, BotTeamState } from './bot-api'
import { deliveryModes } from './bot-work-view'
import type { Project } from './types'

export type TeamTask = Pick<HelperTask, 'id' | 'helper' | 'title' | 'state' | 'updated_at' | 'phase'> & {
  created_at?: number; conversationId?: string; agentId?: string; startedAt?: number; retryAt?: number; poolId?: string; deliveryModes?: BotDelivery[]
  hasTodo?: boolean; reasonCode?: string; idleSince?: number; machineQueuePos?: number; mergeQueuePos?: number
}

export const botTeamTask = (item: BotTeamItem): TeamTask => ({ id: item.task_id, helper: item.helper_id, title: item.title, state: item.state, updated_at: item.updated_at,
  conversationId: item.conversation_id, agentId: item.agent_id, phase: item.phase, startedAt: item.started_at, retryAt: item.retry_at, poolId: item.pool_id,
  hasTodo: item.has_todo, reasonCode: item.reason_code, idleSince: item.idle_since, machineQueuePos: item.machine_queue_pos, mergeQueuePos: item.merge_queue_pos,
  deliveryModes: Array.isArray(item.delivery_modes) ? deliveryModes(item.delivery_modes) : undefined,
})

export function remoteSceneTeams(rows: BotConversation[], bots: Record<string, Bot>, teams: Record<string, BotTeamState>): SceneTeam[] {
  return rows.flatMap((row) => row.project_id ? [{ id: row.project_id, name: bots[row.bot_id]?.name ?? row.title, tasks: (teams[row.bot_id]?.items ?? []).map(botTeamTask) }] : [])
}

export const helperLabel = (task: Pick<TeamTask, 'helper' | 'title'>) => task.helper ? `${task.helper} · ${task.title}` : task.title

/** Current assignments, including those that have not started occupying a slot. */
export function teamTasksOf(project: string, tasks: HelperTask[]): HelperTask[] {
  return tasks.filter((t) => (t.project_id === project || (!project && t.project_id === 'misc')) &&
    !['done', 'merged', 'discarded', 'cancelled'].includes(t.state))
    .sort((a, b) => Number(b.state === 'running') - Number(a.state === 'running') || b.created_at - a.created_at)
}

export const freeTeamSlots = (limit: number | undefined, running: number) => Math.max(0, (limit ?? 0) - running)

export interface SceneTeam {
  id: string
  name: string
  tasks: TeamTask[]
}

export const teamRoom = (project: string) => `team:${project}`

/** Use the same assignments as the team panel; a machine Run is not a bot's helper. */
export function sceneTeams(projects: Project[], tasks: HelperTask[]): SceneTeam[] {
  const teams = projects.filter((p) => !p.archived_at && p.id !== 'misc')
    .map((p) => ({ id: p.id, name: p.name, tasks: teamTasksOf(p.id, tasks) }))
  const supervisor = teamTasksOf('', tasks)
  if (supervisor.length) teams.unshift({ id: '', name: '主管', tasks: supervisor })
  return teams
}
