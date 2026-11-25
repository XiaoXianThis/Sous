import { describe, expect, it } from 'vitest'
import { botTodos, conversations, inThread, TODO_GROUPS, todosOf } from './bot-chat'
import type { BotTodo } from './bot-api'
import type { HelperTask } from './helper-tasks'
import type { Plan } from './topics-plans'
import type { Approval, Message, Project, Thread } from './types'

const thread = (id: string, kind: Thread['kind'], project_id = '', updated_at = 0): Thread =>
  ({ id, title: id, kind, project_id, created_at: 0, updated_at, archived: false })
const project = (id: string, archived_at = 0): Project =>
  ({ id, name: id, repo_url: '', default_mode: '', default_agent: '', nodes: [], created_at: 0, updated_at: 0, archived_at })
const message = (id: string, thread_id: string, seq: number, extra: Partial<Message> = {}): Message =>
  ({ id, thread_id, role: 'assistant', seq, content: id, created_at: seq, ...extra })
const approval = (id: string, review: Approval['review'], status: Approval['status'] = 'pending'): Approval =>
  ({ id, review, status, run_id: '', task_id: '', category: '', escalation: '', title: id, tool_kind: '', detail: '', options: [], option_id: '', created_at: 100 })

const main = thread('main', 'main')
const latest = thread('latest', 'project', 'site', 3)
const old = thread('old', 'chat', 'site', 2)

describe('Bot blocked work todos', () => {
  const base: BotTodo = { id: 'todo', kind: 'blocked_work', bot_id: 'lead', source_id: 'task', created_at: 1,
    reason_code: 'detached_head', action: { type: 'open_task', object_id: 'task' } }

  it('uses its own group, the failure icon and exact reason copy', () => {
    expect(TODO_GROUPS).toEqual(['方案拍板', '提问', '挡下的改动', '受阻的工作', '登录和授权'])
    expect(botTodos([base, { ...base, kind: 'blocked_change', title: '改动' }], [])).toMatchObject([
      { group: '受阻的工作', icon: 'failure', title: '项目不在任何分支上，没有派出去', tip: '项目不在任何分支上，没有派出去' },
      { group: '挡下的改动', icon: 'alert', title: '改动', tip: undefined },
    ])
  })

  it('keeps the provided title and exposes unknown reason codes only as a tip', () => {
    expect(botTodos([{ ...base, title: '检查项目', reason_code: 'binding_changed' }, { ...base, reason_code: 'constructor' }], [])).toMatchObject([
      { title: '检查项目', tip: '项目目录或分支变了，工作已停下' },
      { title: '需要处理', tip: '需要处理（constructor）' },
    ])
  })
})

describe('bot conversation mapping', () => {
  it('keeps the supervisor pinned and coalesces each active project without mixing its history', () => {
    const messages = { main: [message('hello', 'main', 1)], latest: [message('new', 'latest', 11)], old: [message('old', 'old', 7)], other: [message('other', 'other', 20)] }
    const running: HelperTask = { id: 'h', project_id: 'site', thread_id: latest.id, topic_id: '', kind: '', title: 'h', state: 'running', changes: 0, verify_exit: 0, helper: '', created_at: 0, updated_at: 0 }
    const rows = conversations([project('site'), project('other'), project('archived', 1)], [old, latest, main, thread('other', 'project', 'other', 20), thread('meeting', 'meeting', 'site', 99)], messages, { old: 7 }, [running])
    expect(rows.map(({ id }) => id)).toEqual(['', 'other', 'site'])
    expect(rows[2]).toMatchObject({ unread: 1, running: 1, last: { id: 'new' } })
    expect(rows[2].threads.map(({ id }) => id)).toEqual(['latest', 'old'])
    expect(inThread(messages, rows[2].threads).map(({ id }) => id)).toEqual(['old', 'new'])
  })

  it('targets the visible plan card, unresolved ask and user approval only', () => {
    const messages = {
      main: [message('open', 'main', 12, { kind: 'ask' }), message('plan-review', 'main', 13, { kind: 'plan_review', source: { run_id: '', agent: '', project_id: 'site', plan_id: 'plan' } })],
      old: [message('answered', 'old', 9, { kind: 'ask' }), message('answer', 'old', 10, { role: 'user', context: { reply_to: 'answered' } })],
    }
    const rows = conversations([project('site')], [main, old], messages, {}, [])
    const plan = { id: 'plan', title: 'plan', project_id: 'site', status: 'pending', updated_at: 42 } as Plan
    const inbox = { approvals: [approval('user', 'user'), approval('ai', 'ai'), approval('expired', 'user', 'expired')], tasks: [] }
    expect(todosOf(rows, messages, [plan, { ...plan, id: 'approved', status: 'approved' }], inbox, null)).toMatchObject([
      { id: 'approval-user', group: '挡下的改动' },
      { id: 'plan-plan', group: '方案拍板', project: '', thread: 'main' },
      { id: 'open', group: '提问', project: '', thread: 'main' },
    ])
  })
})
