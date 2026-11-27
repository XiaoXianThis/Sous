import { useEffect, useState } from 'react'
import { api } from './api'
import { chat, loadProjectThreads, onHubEvent, useChat } from './app'
import { newestSeq, unreadCount } from './chat-view'
import { type HelperTask } from './helper-tasks'
import { mergeHistory, visibleMessages } from './reduce'
import { topicsApi, touchesTopics, type Plan } from './topics-plans'
import type { Approval, Inbox, Message, Overview, Project, Thread } from './types'
import type { Bot, BotConversation, BotTodo } from './bot-api'

export interface Conversation {
  id: string
  name: string
  project?: Project
  threads: Thread[]
  last?: Pick<Message, 'content' | 'kind' | 'created_at' | 'seq'>
  time: number
  unread: number
  running: number
  remote?: BotConversation
  bot?: Bot
}

export function botConversation(row: BotConversation, bots: Record<string, Bot>, projects: Project[]): Conversation {
  const bot = bots[row.bot_id]
  const last = row.last_message
  return { id: row.id, name: row.kind === 'main' ? bot?.name ?? row.title : row.title,
    project: projects.find((p) => p.id === row.project_id), threads: [], remote: row, bot,
    last: last && { content: last.body_excerpt, kind: last.kind === 'ask' ? 'ask' : undefined, created_at: last.at, seq: last.seq },
    time: last?.at ?? row.updated_at, unread: row.unread_count, running: row.running_count,
  }
}

export const isSupervisor = (row: Conversation) => row.remote ? row.remote.bot_id === 'sup' : !row.id

export function conversations(projects: Project[], threads: Thread[], messages: Record<string, Message[]>, seen: Record<string, number>, tasks: HelperTask[]): Conversation[] {
  const build = (id: string, name: string, list: Thread[], project?: Project): Conversation => {
    const last = list.flatMap((t) => visibleMessages(messages[t.id] ?? []).filter((m) => !m.streaming).slice(-1))
      .sort((a, b) => b.created_at - a.created_at || b.seq - a.seq)[0]
    return { id, name, project, threads: list, last,
      time: Math.max(last?.created_at ?? 0, project?.touched_at ?? 0, ...list.map((t) => t.updated_at)),
      unread: list.reduce((n, t) => n + unreadCount(messages[t.id] ?? [], seen[t.id] ?? 0), 0),
      running: tasks.filter((t) => t.state === 'running' && (t.project_id === id || (!id && t.project_id === 'misc'))).length,
    }
  }
  const active = threads.filter((t) => !t.archived && (t.kind === 'main' || t.kind === 'chat' || t.kind === 'project'))
    .sort((a, b) => b.updated_at - a.updated_at)
  const general = active.filter((t) => !t.project_id).sort((a, b) => Number(b.kind === 'main') - Number(a.kind === 'main'))
  return [build('', '主管', general), ...projects.filter((p) => !p.archived_at && p.id !== 'misc').map((p) =>
    build(p.id, p.name, active.filter((t) => t.project_id === p.id), p)).sort((a, b) => b.time - a.time)]
}

export const TODO_GROUPS = ['方案拍板', '提问', '挡下的改动', '受阻的工作', '登录和授权'] as const
export interface Todo {
  id: string
  title: string
  project: string
  thread?: string
  at: number
  group: typeof TODO_GROUPS[number]
  icon: string
  tip?: string
  message?: Message
  plan?: Plan
  approval?: Approval
  remote?: BotTodo
}

const todoKinds = { plan: ['方案拍板', 'plan'], ask: ['提问', 'ask'], blocked_change: ['挡下的改动', 'alert'], blocked_work: ['受阻的工作', 'failure'], access: ['登录和授权', 'shield'] } as const
const blockedWorkReasons = new Map(Object.entries({
  detached_head: '项目不在任何分支上，没有派出去',
  binding_changed: '项目目录或分支变了，工作已停下',
  unreported_changes: '助手说没改，副本里却有改动',
  recovery_uncertain: '重启后接不上，不确定做到哪了',
  recovery_evidence_incomplete: '重启后证据不全，分支已保留',
  evidence_incomplete: '收尾证据不全，没有合并',
  agent_verification_failed: '验收命令没通过，现场已保留',
  agent_verification_command_missing: '隔离环境里没有验收命令，现场已保留',
  agent_session_ended_idle: '重启时助手已空闲，会话结束，需要时重新派发',
  model_protocol_mismatch: '子 agent 的模型接口类型不匹配',
}))

export function retryInstallLabel(todo?: BotTodo) {
  if (todo?.kind === 'blocked_work' && todo.detail && todo.action?.kind === 'retry_install') return todo.action.label
}

export function botTodos(todos: BotTodo[], all: Conversation[]): Todo[] {
  return todos.map((remote) => {
    const [group, icon] = todoKinds[remote.kind]
    const code = remote.kind === 'blocked_work' ? remote.reason_code : undefined
    const reason = code ? blockedWorkReasons.get(code) : undefined
    const title = remote.merge_todo?.reason === 'review_failed' ? '独立审查未通过' : remote.title?.trim() ? remote.title : remote.kind === 'blocked_work' ? reason ?? '需要处理' : ''
    const tip = remote.kind === 'blocked_work' && !retryInstallLabel(remote) ? reason ?? (code ? `需要处理（${code}）` : '需要处理') : undefined
    return { id: remote.id, title, tip, at: remote.created_at, project: all.find((c) => c.remote?.bot_id === remote.bot_id)?.id ?? '', group, icon, remote }
  })
}

export function todosOf(all: Conversation[], messages: Record<string, Message[]>, plans: Plan[], inbox: Inbox | null, overview: Overview | null): Todo[] {
  const todos: Todo[] = []
  const projectOf = (id?: string) => all.some((c) => c.id === id) ? id! : ''
  const threadProject = new Map(all.flatMap((c) => c.threads.map((t) => [t.id, c.id] as const)))
  const msgs = Object.values(messages).flat()
  const answered = new Set(msgs.flatMap((m) => m.role === 'user' && m.context?.reply_to ? [m.context.reply_to] : []))
  for (const m of msgs) {
    if (m.kind === 'ask' && !m.streaming && !answered.has(m.id) && threadProject.has(m.thread_id)) {
      todos.push({ id: m.id, title: m.content, at: m.created_at, thread: m.thread_id, project: threadProject.get(m.thread_id)!, group: '提问', icon: 'ask', message: m })
    }
  }
  for (const plan of plans) {
    if (plan.status !== 'pending') continue
    const message = msgs.find((m) => m.kind === 'plan_review' && m.source?.plan_id === plan.id && threadProject.has(m.thread_id))
    todos.push({ id: `plan-${plan.id}`, title: plan.title, at: plan.updated_at, thread: message?.thread_id,
      project: message ? threadProject.get(message.thread_id)! : projectOf(plan.project_id), group: '方案拍板', icon: 'plan', message, plan })
  }
  for (const approval of inbox?.approvals ?? []) {
    if (approval.review !== 'user' || approval.status !== 'pending') continue
    const run = overview?.runs.find((r) => r.id === approval.run_id)
    const task = overview?.tasks.find((t) => t.id === approval.task_id)
    const project = projectOf(task?.project_id || run?.project_id)
    const thread = run?.thread_id
    todos.push({ id: `approval-${approval.id}`, title: approval.title, at: approval.created_at,
      project: (thread ? threadProject.get(thread) : undefined) ?? project, thread, group: '挡下的改动', icon: 'alert', approval })
  }
  return todos.sort((a, b) => b.at - a.at)
}

/** Load one existing page per thread without marking it seen or starting any work. */
export function useConversationsData(projects: Project[], threads: Thread[], legacy = true) {
  const projectKey = JSON.stringify(legacy ? projects.filter((p) => p.id !== 'misc' && !p.archived_at).map((p) => p.id).sort() : [])
  const threadKey = JSON.stringify(legacy ? threads.filter((t) => !t.archived && ['chat', 'main', 'project'].includes(t.kind)).map((t) => t.id).sort() : [])
  const [plans, setPlans] = useState<Plan[]>([])
  const [rev, setRev] = useState(0)
  useEffect(() => onHubEvent((ev) => { if (touchesTopics(ev.type)) setRev((n) => n + 1) }), [])
  useEffect(() => {
    const ids: string[] = JSON.parse(projectKey)
    let alive = true
    void (async () => {
      for (const id of ids) {
        if (!alive) break
        await loadProjectThreads(id)
      }
    })()
    return () => { alive = false }
  }, [projectKey])
  useEffect(() => {
    const ids: string[] = JSON.parse(threadKey)
    let alive = true
    void (async () => {
      for (const id of ids) {
        if (!alive) break
        if (chat.state.messages[id] !== undefined) continue
        try {
          const page = await api.messages(id)
          if (!alive) break
          mergeHistory(chat.state, id, page.messages)
          chat.emit()
        } catch { /* the selected thread will retry on open */ }
      }
    })()
    return () => { alive = false }
  }, [threadKey])
  useEffect(() => {
    let alive = true
    const timer = setTimeout(() => {
      const ids: string[] = JSON.parse(projectKey)
      void Promise.all(ids.map((id) => topicsApi.plans(id).then((r) => r.plans ?? [], () => []))).then((lists) => {
        if (alive) setPlans(lists.flat())
      })
    }, 150)
    return () => { alive = false; clearTimeout(timer) }
  }, [projectKey, rev])
  return { plans, setPlans }
}

export function useConversationSeen(conversation: Conversation, visible: boolean, mark: (id: string, seq: number) => void) {
  const state = useChat()
  const latest = JSON.stringify(conversation.threads.map((t) => [t.id, newestSeq(state.messages[t.id] ?? [])]))
  useEffect(() => {
    const read = () => {
      if (!visible || document.visibilityState !== 'visible') return
      for (const [id, seq] of JSON.parse(latest) as [string, number][]) mark(id, seq)
    }
    read()
    document.addEventListener('visibilitychange', read)
    return () => document.removeEventListener('visibilitychange', read)
  }, [visible, latest, mark])
}

export function inThread(messages: Record<string, Message[]>, threads: Thread[]): Message[] {
  return threads.flatMap((t) => visibleMessages(messages[t.id] ?? [])).sort((a, b) => a.seq - b.seq)
}
