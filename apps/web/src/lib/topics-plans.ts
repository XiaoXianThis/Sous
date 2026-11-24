// Topics and plans (docs/api/core-topics-plans.md, decision 0034): the
// project inbox, project topics with a discussion thread and a board card,
// and plans the user approves once. Requests and pure helpers.
import { request } from './api'

export type SignalStatus = 'pending' | 'ignored' | 'topic' | 'needs_user'

export interface Signal {
  id: string
  project_id: string
  source: string
  author?: string
  url?: string
  content: string
  attachments: string[]
  urgent: boolean
  status: SignalStatus
  kind?: string
  urgency?: string
  reason?: string
  topic_id?: string
  received_seq: number
  created_at: number
  triaged_at?: number
  updated_at: number
}

export interface Board {
  conclusion: string
  open_questions: string[]
  rejected: { idea: string; reason: string }[]
}

export type TopicGroup = 'needs_you' | 'discussing' | 'executing' | 'ended'

export interface PlanBrief { id: string; title: string; version: number; status: PlanStatus }
export interface TaskBrief { id: string; title: string; kind: string; state: string; plan_id?: string }

export interface ProjectTopic {
  id: string
  project_id: string
  thread_id: string
  title: string
  kind?: string
  status: 'open' | 'closed'
  stage: 'discussing' | 'planned' | 'executing' | 'resolved' | 'ended'
  close_reason?: string
  summary?: string
  heat: number
  board: Board
  origin?: string
  created_at: number
  updated_at: number
  group: TopicGroup
  signals: number
  plans: PlanBrief[]
  tasks: TaskBrief[]
  links?: { from: string; to: string; kind: string }[]
}

export type PlanStatus = 'draft' | 'pending' | 'approved' | 'executing' | 'done' | 'rejected' | 'superseded'

export interface PlanTask { kind: string; title: string; goal: string; acceptance: string; depends_on?: number[] }

export interface PlanBody {
  problem: string
  approach: string
  out_of_scope: string
  acceptance: string[]
  risks: string
  tasks: PlanTask[]
  delivery: 'branch' | 'merge' | 'pr'
}

export interface Plan {
  id: string
  project_id: string
  topic_id: string
  topic_ids: string[]
  previous_id?: string
  version: number
  title: string
  status: PlanStatus
  body: PlanBody
  note?: string
  approved_by?: string
  approved_via?: string
  approved_at?: number
  reject_reason?: string
  task_ids: string[]
  created_at: number
  updated_at: number
}

export interface PlanComment { id: string; plan_id: string; section: Section; index: number; text: string; created_at: number }

export interface PlanView {
  plan: Plan
  previous?: Plan
  versions: PlanBrief[]
  comments: PlanComment[]
  tasks: TaskBrief[]
  topic?: ProjectTopic
}

const enc = encodeURIComponent

export const topicsApi = {
  signals: (project: string, status: SignalStatus | '' = '') =>
    request<{ signals: Signal[] }>('GET', `/api/v1/signals?project=${enc(project)}${status ? `&status=${status}` : ''}`),
  addSignal: (project: string, text: string, extra: { source?: string; author?: string; url?: string; attachments?: string[] } = {}) =>
    request<{ signal: Signal; duplicate: boolean }>('POST', '/api/v1/signals', { project_id: project, text, ...extra }),
  restore: (id: string) => request<{ signal: Signal }>('POST', `/api/v1/signals/${enc(id)}/restore`, {}),
  topics: (project: string) => request<{ topics: ProjectTopic[] }>('GET', `/api/v1/projects/${enc(project)}/topics`),
  createTopic: (project: string, title: string) =>
    request<{ topic: ProjectTopic }>('POST', `/api/v1/projects/${enc(project)}/topics`, { title }),
  topic: (id: string) => request<{ topic: ProjectTopic; signals: Signal[] }>('GET', `/api/v1/project-topics/${enc(id)}`),
  closeTopic: (id: string, reason: string, summary = '') =>
    request<{ topic: ProjectTopic }>('POST', `/api/v1/project-topics/${enc(id)}/close`, { reason, summary }),
  plans: (project: string) => request<{ plans: Plan[] }>('GET', `/api/v1/projects/${enc(project)}/plans`),
  plan: (id: string) => request<PlanView>('GET', `/api/v1/plans/${enc(id)}`),
  approve: (id: string, via: 'plan_page' | 'main_chat') => request<PlanView>('POST', `/api/v1/plans/${enc(id)}/approve`, { via }),
  reject: (id: string, reason: string, closeTopic: boolean) =>
    request<PlanView>('POST', `/api/v1/plans/${enc(id)}/reject`, { reason, close_topic: closeTopic }),
  comment: (id: string, section: Section, index: number, text: string) =>
    request<PlanView>('POST', `/api/v1/plans/${enc(id)}/comments`, { section, index, text }),
  requestChanges: (id: string, note = '') => request<PlanView>('POST', `/api/v1/plans/${enc(id)}/request-changes`, { note }),
  start: (id: string) => request<PlanView>('POST', `/api/v1/plans/${enc(id)}/start`, {}),
}

export const groupText: Record<TopicGroup, string> = { needs_you: '需要你', discussing: '讨论中', executing: '执行中', ended: '已结束' }
export const GROUPS: TopicGroup[] = ['needs_you', 'discussing', 'executing', 'ended']

/** Topics by group in page order (§6.1), each group most recently active first. */
export function groupTopics(topics: ProjectTopic[]): { group: TopicGroup; topics: ProjectTopic[] }[] {
  return GROUPS.map((group) => ({
    group,
    topics: topics.filter((t) => (GROUPS.includes(t.group) ? t.group : 'discussing') === group).sort((a, b) => b.updated_at - a.updated_at),
  })).filter((g) => g.topics.length > 0)
}

export const closeReasonText: Record<string, string> = {
  resolved: '已解决', direct: '已直接处理', rejected: '未通过', no_conclusion: '无结论', shelved: '搁置', merged: '已并入其他话题',
}

export const stageText: Record<ProjectTopic['stage'], string> = {
  discussing: '讨论中', planned: '已有方案', executing: '执行中', resolved: '已解决', ended: '已结束',
}

/** One short line on where a topic stands. */
export function topicStatus(t: Pick<ProjectTopic, 'status' | 'stage' | 'close_reason' | 'heat'>): string {
  const state = t.status === 'closed' ? (closeReasonText[t.close_reason ?? ''] ?? '已结束') : stageText[t.stage] ?? '讨论中'
  return t.heat > 0 ? `${state} · ${t.heat} 条线索` : state
}

export const planStatusText: Record<PlanStatus, string> = {
  draft: '草稿', pending: '待你确认', approved: '已通过', executing: '执行中', done: '已完成', rejected: '被否决', superseded: '被新版本取代',
}

export const deliveryText: Record<PlanBody['delivery'], string> = { branch: '建分支', merge: '自动合并', pr: '推送并开 PR' }

export const taskKindText: Record<string, string> = { dev: '开发', review: '验收', research: '调研', repro: '复现', proto: '原型' }

export type Section = 'problem' | 'approach' | 'out_of_scope' | 'acceptance' | 'risks' | 'tasks' | 'delivery'

export const SECTIONS: { key: Section; title: string }[] = [
  { key: 'problem', title: '要解决什么' },
  { key: 'approach', title: '做法' },
  { key: 'out_of_scope', title: '不做什么' },
  { key: 'acceptance', title: '验收标准' },
  { key: 'risks', title: '风险和回滚' },
  { key: 'tasks', title: '任务拆分' },
  { key: 'delivery', title: '交付方式' },
]

/** A section's paragraphs as text: list sections have one per item. */
export function paragraphs(body: PlanBody | undefined, s: Section): string[] {
  if (!body) return []
  switch (s) {
    case 'acceptance': return body.acceptance ?? []
    case 'tasks': return (body.tasks ?? []).map((t, i) => {
      const deps = t.depends_on?.length ? `（先做 ${t.depends_on.map((d) => d + 1).join('、')}）` : ''
      return `${i + 1}. [${taskKindText[t.kind] ?? t.kind}] ${t.title}${deps}：${t.goal} · 验收：${t.acceptance}`
    })
    case 'delivery': return body.delivery ? [deliveryText[body.delivery] ?? body.delivery] : []
    default: return (body[s] ?? '').split(/\n\s*\n/).map((p) => p.trim()).filter(Boolean)
  }
}

/** Whether each paragraph of the new version is new or changed against the old one (v2 against v1). */
export function changedParagraphs(prev: PlanBody | undefined, cur: PlanBody, s: Section): boolean[] {
  const now = paragraphs(cur, s)
  if (!prev) return now.map(() => false)
  const before = new Set(paragraphs(prev, s))
  return now.map((p) => !before.has(p))
}

/** Paragraphs of the old version that the new one dropped. */
export function removedParagraphs(prev: PlanBody | undefined, cur: PlanBody, s: Section): string[] {
  if (!prev) return []
  const now = new Set(paragraphs(cur, s))
  return paragraphs(prev, s).filter((p) => !now.has(p))
}

/**
 * Pasted feedback as signals: blocks separated by blank lines or "---"
 * lines, each one signal. A single block stays one signal.
 */
export function splitSignals(text: string): string[] {
  return text
    .replace(/\r\n/g, '\n')
    .split(/\n\s*(?:-{3,}\s*)?\n|\n-{3,}\n/)
    .map((s) => s.trim())
    .filter(Boolean)
}

/** Whether an ignored signal may still be restored (kept 30 days). */
export function restorable(s: Pick<Signal, 'status' | 'triaged_at'>, now = Date.now()): boolean {
  return s.status === 'ignored' && !!s.triaged_at && now - s.triaged_at < 30 * 24 * 3600 * 1000
}

export const signalStatusText: Record<SignalStatus, string> = { pending: '待分拣', ignored: '已忽略', topic: '已归入话题', needs_user: '待你判断' }

/** Hub events that change topics, plans or the inbox. */
export function touchesTopics(type: string): boolean {
  return type.startsWith('signal.') || type.startsWith('topic.') || type.startsWith('plan.') || type === 'task.status' || type === 'task.created'
}
