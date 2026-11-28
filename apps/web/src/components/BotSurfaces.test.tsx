import { act, type ReactNode } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../lib/api'
import { ui } from '../lib/app'
import { botApi, type Bot, type BotConversation, type BotMessage, type BotTeamItem, type BotTodo, type ModelFailureCause } from '../lib/bot-api'
import { botConversation, botTodos } from '../lib/bot-chat'
import { latestTaskReport, linkedTaskCards, pendingTaskTodos, projectTaskFollowUps, taskAnchors, taskFollowUp, taskOf } from '../lib/bot-result'
import { botSession, useBotSession } from '../lib/bot-session'
import type { HubEvent } from '../lib/types'
import ChatPanel from './ChatPanel'
import BotMemories from './BotMemories'
import { BotPermissionFields } from './BotDialogs'
import BotTeam from './BotTeam'
import { BotTimelineMessage, isBotTimelineRow, toTimelineMessage } from './BotTimelineMessage'
import { QuotaTable, TaskPhase } from './BotWorkParts'
import NotesDialog from './NotesDialog'

;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

let root: Root
let el: HTMLDivElement
beforeEach(() => {
  el = document.createElement('div')
  document.body.append(el)
  root = createRoot(el)
})
afterEach(() => {
  act(() => { root.unmount(); botSession.reset(); ui.state.notesOpen = false })
  el.remove()
  vi.restoreAllMocks()
})

async function render(view: ReactNode) { await act(async () => root.render(view)) }

const report: BotMessage = { id: 'report', seq: 3, conversation_id: 'c', from: 'bot:lead',
  kind: 'report', body: '已整理导航。', authority: 'data', to: ['user'], copies: [], about: [{ type: 'task', id: 'task' }],
  attachments: [], refs: [], urgent: false, wait: false, presentation: 'bubble', legacy: false, receipts: [], created_at: 1 }
const task: BotTeamItem = { id: 'task', task_id: 'task', helper_id: 'helper', title: '整理导航', state: 'done', updated_at: 1 }

describe('Bot result card', () => {
  it.each([[0, 2, '1 文件 +0 −2'], [7, undefined, '1 文件']] as const)('shows exact line counts only together', async (lines_added, lines_removed, label) => {
    await render(<BotTimelineMessage message={toTimelineMessage(report)} remote={report}
      result={{ ...task, file_count: 1, lines_added, lines_removed }} grouped={false}
      readOnly onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />)
    expect(el.querySelector('.bc-file-count')?.textContent).toBe(label)
  })

  it.each([12, 0, undefined])('only renders the count line when Core provides file_count (%s)', async (file_count) => {
    const onResult = vi.fn()
    await render(<BotTimelineMessage message={toTimelineMessage(report)} remote={report} result={{ ...task, file_count }} grouped={false}
      readOnly onResult={onResult} onPlan={vi.fn()} onApprove={vi.fn()} />)
    const count = el.querySelector('.bc-file-count')
    expect(count?.textContent).toBe(file_count === undefined ? undefined : `${file_count} 文件`)
    expect(count?.querySelector('.bc-mono')?.textContent).toBe(file_count === undefined ? undefined : String(file_count))
    expect(el.querySelector('[data-locate="report"] .bc-avatar')).not.toBeNull()
    expect(el.textContent).not.toMatch(/[+−]\d/)
    expect(el.textContent).toContain(task.title)
    act(() => el.querySelector('button')?.click())
    expect(onResult).toHaveBeenCalledExactlyOnceWith(task.id)
  })
})

it('groups ordinary Bot cards and locates the folded handoff itself', async () => {
  const ask: BotMessage = { ...report, id: 'ask', from: 'user', kind: 'ask', about: [], receipts: [{ recipient: 'bot:lead', state: 'replied', authority: 'instruction', reply_message_id: 'actual-reply' }], handoff: { by: 'sup', original_message_id: 'first' } }
  const plan: BotMessage = { ...report, id: 'plan', kind: 'info', presentation: 'todo', about: [{ type: 'plan', id: 'p' }] }
  const delegate: BotMessage = { ...report, id: 'delegate', kind: 'delegate', to: ['agent:codex'], body: '检查导航', about: [], quote: { message_id: 'first', body: '先看首页', attachments: [] } }
  const event: BotMessage = { ...report, id: 'event', kind: 'info', presentation: 'event', about: [] }
  const jump = vi.fn()
  const locate = vi.fn()
  await render(<>{[ask, report, plan, delegate, event].map((m) => <BotTimelineMessage key={m.id} message={toTimelineMessage(m)} remote={m}
    grouped={m !== ask && m !== report} readOnly supervisorMain="main" onJump={jump} onLocate={locate} onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />)}</>)
  for (const m of [report, plan, delegate]) expect(isBotTimelineRow(m)).toBe(true)
  expect(isBotTimelineRow(event)).toBe(false)
  expect(el.querySelectorAll('.bc-bot-message')).toHaveLength(3)
  expect(el.querySelectorAll('.bc-bot-message .bc-avatar')).toHaveLength(1)
  const askRow = el.querySelector('[data-locate="ask"]')!
  expect(askRow.querySelector('.bc-user-bubble, .bc-bot-message')).toBeNull()
  const fold = askRow.querySelector('details')!
  expect(fold.open).toBe(false)
  expect(fold.textContent).toContain(ask.body)
  act(() => askRow.querySelector<HTMLButtonElement>('[data-receipt-state=replied] button')!.click())
  expect(locate).toHaveBeenCalledExactlyOnceWith('actual-reply')
  const handoff = askRow.querySelector<HTMLButtonElement>('.bc-handoff')!
  act(() => handoff.click())
  expect(jump).toHaveBeenCalledExactlyOnceWith('main', 'first')
  expect(el.querySelector('.bc-delegate blockquote')?.textContent).toContain('先看首页')
  expect(el.querySelector('[data-locate="delegate"] .bc-delegate')?.textContent).toContain('codex')
})

it('removes obsolete approval rows and adjacent duplicate states without moving the task card', async () => {
  const lead: Bot = { id: 'lead', kind: 'lead', name: '官网', avatar: { kind: 'initial', value: '官' }, persona: '', profile_version: 1, perm_version: 1 }
  const remote: BotConversation = { id: 'c', kind: 'main', bot_id: lead.id, title: lead.name, archived: false, read_only: true,
    updated_at: 1, last_message_seq: 3, unread_count: 0, needs_user_count: 1, running_count: 0 }
  const conversation = botConversation(remote, { [lead.id]: lead }, [])
  const onLocate = vi.fn()
  const delegate: BotMessage = { ...report, id: 'delegate', seq: 1, kind: 'delegate', summary: '任务说明' }
  const notice: BotMessage = { ...report, id: 'waiting', seq: 2, from: 'system', kind: 'info', presentation: 'todo', body: '等待审查' }
  const wake: BotMessage = { ...report, id: 'wake', from: 'system', presentation: 'event', body: '普通助手过程', summary: '等待审查' }
  const todo: BotTodo = { id: 'todo', kind: 'blocked_change', source_id: 'task', bot_id: lead.id, conversation_id: remote.id,
    message_id: notice.id, title: notice.body, created_at: 1, reason_code: 'needs_review',
    merge_todo: { task_id: 'task', reason: 'needs_review', revision: 1, path_count: 0, review_status: 'pending' } }
  let messages = [delegate, notice, wake]
  let pending = [todo]
  let state: BotTeamItem['state'] = 'done'
  let seq = 10
  vi.spyOn(botApi, 'conversations').mockImplementation(async () => ({ conversations: [remote], last_seq: seq }))
  vi.spyOn(botApi, 'conversation').mockImplementation(async () => ({ conversation: remote, bot: lead, children: [], last_seq: seq }))
  vi.spyOn(botApi, 'bots').mockResolvedValue({ bots: [lead], last_seq: seq })
  vi.spyOn(botApi, 'messages').mockImplementation(async () => ({ messages, parts: [], last_seq: seq }))
  vi.spyOn(botApi, 'read').mockImplementation(async (_, through) => ({ conversation_id: remote.id, read_seq: through, unread_count: 0, last_seq: seq }))
  vi.spyOn(botApi, 'todos').mockImplementation(async () => ({ todos: pending, counts: { plan: 0, ask: 0, access: 0, blocked_change: pending.length }, last_seq: seq }))
  const team = vi.spyOn(botApi, 'team').mockImplementation(async (_, finished) => ({ bot_id: lead.id, max_parallel: 1, running_count: 0,
    queued_count: 0, items: finished ? [{ ...task, state }] : [], last_seq: seq }))
  function Panel() {
    const bots = useBotSession()
    return <ChatPanel conversation={conversation} tasks={[]} teamOpen={false} onTeam={vi.fn()} onBack={vi.fn()} onProfile={vi.fn()}
      onTask={vi.fn()} onPlan={vi.fn()} onResult={vi.fn()} onApprove={vi.fn()} onArchive={vi.fn()} onLocate={onLocate}
      plans={[]} todos={botTodos(bots.todos?.todos ?? [], [conversation])} focusInput={0} backLabel="返回" />
  }
  const publish = (type: string, payload: object = {}) => botSession.event({ id: String(++seq), seq, type, actor: 'system', ts: 1,
    payload: { bot_id: lead.id, conversation_id: remote.id, ...payload } } as HubEvent)
  const rows = () => [...el.querySelectorAll<HTMLButtonElement>('.bc-event button')]
  await botSession.start()
  await render(<Panel />)
  expect(team).toHaveBeenCalledWith(lead.id, true)
  expect(rows()).toHaveLength(0)
  const card = el.querySelector('[data-task-card="task"]')
  expect(card?.textContent).toContain('等你处理 · 等待审查')
  const approved = { ...notice, id: 'approved', seq: 4, body: '审查已通过，等你确认合并' }
  const approvalReport: BotMessage = { ...wake, id: 'approval-report', seq: 5, report_kind: 'approval', report_state: 'review_required', summary: approved.body }
  const gap: BotMessage = { ...report, id: 'gap', seq: 3, from: 'user', kind: 'chat', about: [], body: '先看一下' }
  messages = [...messages, gap, approved, approvalReport]
  pending = [{ ...todo, message_id: approved.id, merge_todo: { task_id: 'task', reason: 'needs_review', revision: 1, path_count: 1, approval: true } }]
  await act(async () => {
    publish('bot.message.created', { message_id: approved.id })
    publish('bot.todo.changed', { todo_id: todo.id, kind: todo.kind, message_id: approved.id, action: 'upsert' })
  })
  expect(rows().map((line) => line.textContent)).toEqual(['整理导航 · 等你处理 · 审查已通过，等你确认合并'])
  act(() => rows()[0].click())
  expect(onLocate).toHaveBeenCalledExactlyOnceWith(delegate.id)
  const separator: BotMessage = { ...report, id: 'conversation', seq: 6, from: 'user', kind: 'chat', about: [], body: '请合并' }
  const merged: BotMessage = { ...wake, id: 'merged', seq: 7, report_kind: 'delivery', report_state: 'merged', summary: undefined, body: '不显示在跟进行' }
  messages = [...messages, separator, merged]
  pending = []
  state = 'merged'
  await act(async () => {
    publish('bot.todo.changed', { todo_id: todo.id, kind: todo.kind, action: 'remove' })
    publish('bot.message.created', { message_id: merged.id })
    publish('bot.team.changed')
  })
  const finishedRows = ['整理导航 · 完成 · 已合并']
  expect(rows().map((line) => line.textContent)).toEqual(finishedRows)
  expect(el.querySelector('[data-task-card="task"]')).toBe(card)
  act(() => root.unmount())
  root = createRoot(el)
  await render(<Panel />)
  expect(rows().map((line) => line.textContent)).toEqual(finishedRows)
  expect(el.querySelectorAll('[data-task-card]')).toHaveLength(1)
  expect(el.textContent).not.toContain('普通助手过程')
})

describe('one card per task', () => {
  const delegate: BotMessage = { ...report, id: 'd', seq: 1, kind: 'delegate', to: ['helper:codex'], body: '在根目录创建 hello.txt，内容为 hello',
    summary: '创建 hello.txt', about: [{ type: 'task', id: 't1' }] }
  const done: BotMessage = { ...report, id: 'r', seq: 2, from: 'system', to: ['bot:lead'], presentation: 'event',
    body: '助手任务「创建 hello.txt」：已完成\n\n改动 1 个文件。', result_summary: '已写入 hello', about: [{ type: 'task', id: 't1' }] }

  async function timeline(messages: BotMessage[], onLocate = vi.fn(), state: BotTeamItem['state'] = 'done', todo?: BotTodo) {
    const anchors = taskAnchors(messages)
    const result = { ...task, id: 't1', task_id: 't1', state, phase: state === 'running' && messages.length === 1 ? 'idle' : undefined, file_count: 1 }
    const { rows } = projectTaskFollowUps(messages, anchors, linkedTaskCards([result]), [result], pendingTaskTodos(todo ? [todo] : []), new Map(), new Set(), new Map())
    await render(<>{messages.flatMap((m) => {
      const followUp = rows.get(m.id)
      if (!followUp && taskFollowUp(m, anchors)) return []
      const anchored = m.kind === 'delegate' && !followUp ? taskOf(m) : undefined
      return [<BotTimelineMessage key={m.id} message={toTimelineMessage(m)} remote={m} grouped={false} readOnly
        followUp={followUp} onLocate={onLocate} taskTodo={anchored ? todo : undefined} report={anchored ? latestTaskReport(messages, anchored) : undefined}
        task={anchored ? { id: anchored, helper: 'codex', title: '创建 hello.txt', state: 'running', updated_at: 1, phase: 'idle' } : undefined}
        result={result} onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />]
    })}</>)
  }

  it('renders an adjacent delegate and report as one card without a duplicate event line', async () => {
    const onLocate = vi.fn()
    await timeline([delegate, done], onLocate)
    expect(el.querySelectorAll('.bc-delegate, .bc-message-card')).toHaveLength(1)
    const card = el.querySelector('[data-locate="d"] .bc-delegate')!
    expect(card.textContent).toContain('创建 hello.txt')
    expect(card.querySelector('.bc-work-status')?.textContent).toBe('完成 · 执行结束 · 已写入 hello')
    expect(card.querySelector('.bc-file-count')?.textContent).toBe('1 文件')
    expect(card.querySelector('details.bc-brief')?.hasAttribute('open')).toBe(false)
    expect(el.querySelector('[data-locate="r"]')).toBeNull()
    expect(onLocate).not.toHaveBeenCalled()
    expect(isBotTimelineRow(done, undefined, 'd')).toBe(false)
  })

  it('keeps legacy summary, body, and transcript out of both forms of task card and the follow-up', async () => {
    const transcriptOnly = { ...done, result_summary: undefined, summary: '旧摘要', body: '普通助手过程', transcript_tail: '私有过程尾段' }
    await timeline([delegate, transcriptOnly], vi.fn(), 'running')
    expect(el.querySelector('[data-task-card] .bc-work-status')?.textContent).toBe('进行中 · 运行中')
    expect(el.textContent).not.toMatch(/旧摘要|普通助手过程|私有过程尾段/)
    await timeline([transcriptOnly])
    expect(el.querySelectorAll('[data-task-card]')).toHaveLength(1)
    expect(el.querySelector('.bc-work-status')?.textContent).toBe('完成 · 执行结束')
    expect(el.textContent).not.toMatch(/旧摘要|普通助手过程|私有过程尾段/)
    await timeline([{ ...transcriptOnly, result_summary: '明确的成果摘要' }])
    expect(el.textContent).toContain('明确的成果摘要')
  })

  const gap: BotMessage = { ...done, id: 'gap', from: 'user', kind: 'chat', about: [], body: '补充说明' }

  it('labels a follow-up by the live task state and leaves the reason to an open blocked-work todo', async () => {
    const blockedReport = { ...done, result_summary: '隔离环境里找不到验收命令' }
    await timeline([delegate, gap, blockedReport], vi.fn(), 'done', { id: 'todo', kind: 'blocked_work', source_id: 't1', bot_id: 'lead', title: blockedReport.result_summary, created_at: 1 })
    expect(el.querySelector('[data-locate="r"] .bc-event button')?.textContent).toBe('整理导航 · 等你处理 · 受阻')
    await timeline([delegate, gap, blockedReport], vi.fn(), 'failed')
    expect(el.querySelector('[data-locate="r"] .bc-event button')?.textContent).toBe('整理导航 · 失败 · 隔离环境里找不到验收命令')
    await timeline([delegate, gap, blockedReport], vi.fn(), 'running')
    expect(el.querySelector('[data-locate="r"] .bc-event button')?.textContent).toBe('整理导航 · 进行中 · 运行中 · 隔离环境里找不到验收命令')
  })

  it.each([
    ['merged', '已合并', '已合并到项目'], ['cancelled', '已叫停', '助手已叫停。'], ['discarded', '已丢弃', '候选分支已保留'],
  ] as const)('uses finished-team state for a %s follow-up after the todo closes', async (state, detail, summary) => {
    await timeline([delegate, gap, { ...done, result_summary: summary }], vi.fn(), state)
    const line = el.querySelector('[data-locate="r"] .bc-event button')
    expect(line?.textContent?.trim()).toBe(`整理导航 · 完成 · ${detail} · ${summary}`)
    expect(line?.querySelector('svg')).not.toBeNull()
  })

  it.each([
    ['pending', '等待审查'],
    ['changed', '候选已更新，需要重新审查'],
    ['approved', '审查已通过，等你确认合并'],
    ['legacy', '等待审查或确认'],
    ['rejected', '审查未通过'],
  ] as const)('shows the %s substate on the original card without trusting the todo title', async (substate, status) => {
    const title = '无关的待办标题'
    const notice: BotMessage = { ...done, id: 'merge', seq: 3, kind: 'info', presentation: 'todo', body: title }
    const todo: BotTodo = { id: 'todo', kind: 'blocked_change', source_id: 't1', bot_id: 'lead', reason_code: 'needs_review',
      title, message_id: notice.id, created_at: 1, action: { type: 'review_change', object_id: 't1' },
      merge_todo: substate === 'legacy' ? undefined : { task_id: 't1', revision: 1, path_count: 0, reason: substate === 'rejected' ? 'review_failed' : 'needs_review',
        approval: substate === 'approved', review_status: substate === 'pending' || substate === 'changed' ? substate : undefined } }
    const messages = [delegate, done, notice]
    const locate = vi.fn()
    const draw = (state: BotTeamItem['state']) => timeline(messages, locate, state, state === 'merged' ? undefined : todo)
    await draw('done')
    expect(el.querySelector('[data-locate="r"]')).toBeNull()
    expect(el.querySelector('[data-locate="merge"]')).toBeNull()
    expect(locate).not.toHaveBeenCalled()
    const card = el.querySelector('.bc-delegate')
    expect(card?.textContent).toContain(status)
    expect(el.querySelectorAll('.bc-delegate, .bc-message-card')).toHaveLength(1)
    await draw('merged')
    expect(el.querySelector('.bc-delegate')).toBe(card)
    expect(card?.textContent).toContain('已合并')
    expect(card?.textContent).not.toContain(status)
    expect(el.querySelectorAll('.bc-delegate, .bc-message-card')).toHaveLength(1)
  })

  it('reuses the original card for a linked conflict task and directs details to the new task', async () => {
    const repair: BotMessage = { ...delegate, id: 'repair-delegate', seq: 3, about: [{ type: 'task', id: 'repair' }] }
    const original = { ...task, task_id: 't1', state: 'done' } as const
    const onResult = vi.fn()
    const draw = (state: BotTeamItem['state'], todo?: BotTodo, messages = [delegate, done, repair]) => {
      const result: BotTeamItem = { ...task, task_id: 'repair', follows: 't1', state, phase: state === 'queued' ? 'waiting_machine' : undefined, updated_at: 2 }
      const chain = linkedTaskCards([original, result])
      const anchors = taskAnchors(messages, chain.root)
      const { rows } = projectTaskFollowUps(messages, anchors, chain, [original, result], pendingTaskTodos(todo ? [todo] : []), new Map(), new Set(), new Map())
      return render(<>{messages.flatMap((m) => {
        const id = taskOf(m)!
        const followUp = rows.get(m.id)
        if (!followUp && taskFollowUp(m, anchors, chain.root)) return []
        return [<BotTimelineMessage key={m.id} message={toTimelineMessage(m)} remote={m} grouped={false} readOnly
          cardTaskId={chain.root(id)} currentTaskId={chain.current(id)} followUp={followUp}
          result={result} taskTodo={todo} onPlan={vi.fn()} onApprove={vi.fn()} onResult={onResult} />]
      })}</>)
    }
    await draw('queued')
    const card = el.querySelector('[data-task-card="t1"]')!
    expect(card.getAttribute('data-locate')).toBe(delegate.id)
    expect(card.textContent).toContain('进行中 · 解决冲突')
    await draw('done', { id: 'review', source_id: 'repair', bot_id: 'lead', kind: 'blocked_change', reason_code: 'needs_review', created_at: 1,
      merge_todo: { task_id: 'repair', reason: 'needs_review', revision: 1, path_count: 0, review_status: 'pending' } })
    expect(card.textContent).toContain('等你处理 · 等待审查')
    await draw('merged')
    expect(card.textContent).toContain('完成 · 已合并')
    expect(el.querySelector('[data-task-card]')).toBe(card)
    expect(el.querySelectorAll('[data-task-card]')).toHaveLength(1)
    act(() => card.querySelector<HTMLButtonElement>('.bc-actions button')!.click())
    expect(onResult).toHaveBeenCalledExactlyOnceWith('repair')
    await draw('merged', undefined, [repair])
    expect(el.querySelector('[data-task-card="t1"]')?.getAttribute('data-locate')).toBe(repair.id)
    expect(el.querySelectorAll('[data-task-card]')).toHaveLength(1)
  })

  it('shows the live status on the anchored card while the task runs', async () => {
    await timeline([delegate], vi.fn(), 'running')
    expect(el.querySelectorAll('.bc-delegate')).toHaveLength(1)
    expect(el.querySelector('.bc-delegate .bc-work-status')?.textContent).toBe('进行中 · 空闲')
    expect(el.querySelector('.bc-task-done')).toBeNull()
  })

  it('keeps a lone report as its result card when no earlier anchor is loaded', async () => {
    await timeline([done])
    expect(el.querySelectorAll('.bc-message-card')).toHaveLength(1)
  })
})

it.each([
  ['创建 hello.txt', '↪ 交给 test-project 负责人 · 创建 hello.txt'],
  [undefined, '↪ 已移交 test-project 负责人'],
] as const)('renders the handoff line with summary %s', async (summary, text) => {
  const handoff: BotMessage = { ...report, id: 'h', kind: 'info', presentation: 'event', about: [], body: '↪ 已移交 test-project 负责人', summary,
    handoff: { target_conversation_id: 'tc', target_message_id: 'tm' } }
  const jump = vi.fn()
  await render(<BotTimelineMessage message={toTimelineMessage(handoff)} remote={handoff} grouped={false} readOnly onJump={jump}
    onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />)
  const line = el.querySelector<HTMLButtonElement>('.bc-handoff')!
  expect(line.textContent).toBe(text)
  expect(line.classList.contains('bc-ell')).toBe(true)
  expect(!!line.querySelector('.bc-faint')).toBe(!!summary)
  act(() => line.click())
  expect(jump).toHaveBeenCalledExactlyOnceWith('tc', 'tm')
})

it('appends the summary to the target-side handoff marker', async () => {
  const moved: BotMessage = { ...report, id: 'm', kind: 'chat', about: [], summary: '创建 hello.txt', handoff: { by: 'sup', original_message_id: 'first' } }
  await render(<BotTimelineMessage message={toTimelineMessage(moved)} remote={moved} grouped={false} readOnly supervisorMain="main" onJump={vi.fn()}
    onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />)
  expect(el.querySelector('.bc-handoff')?.textContent).toBe('↪ 主管 移交了你的原话 · 创建 hello.txt')
})

it('keeps the full handoff note in a collapsed fold under the marker', async () => {
  const moved: BotMessage = { ...report, id: 'm', kind: 'chat', about: [], summary: '创建 hello.txt', note_id: 'n', handoff: { by: 'sup', original_message_id: 'first' } }
  await render(<BotTimelineMessage message={toTimelineMessage(moved)} remote={moved} grouped={false} readOnly supervisorMain="main" onJump={vi.fn()}
    note={'创建 hello.txt\n\n内容写 hi，放在仓库根目录。'} onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />)
  expect(el.querySelector('.bc-handoff')?.textContent).toBe('↪ 主管 移交了你的原话 · 创建 hello.txt')
  const fold = el.querySelector<HTMLDetailsElement>('details.bc-tool-fold')!
  expect(fold.open).toBe(false)
  expect(fold.querySelector('summary')?.textContent).toBe('主管备注')
  expect(fold.textContent).toContain('放在仓库根目录')
})

it('adds no note fold when the note is just the summary', async () => {
  const moved: BotMessage = { ...report, id: 'm', kind: 'chat', about: [], summary: '创建 hello.txt', handoff: { by: 'sup', original_message_id: 'first' } }
  await render(<BotTimelineMessage message={toTimelineMessage(moved)} remote={moved} grouped={false} readOnly supervisorMain="main" onJump={vi.fn()}
    note="创建 hello.txt" onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />)
  expect(el.querySelector('details.bc-tool-fold')).toBeNull()
})

it('uses the child todo deadline and removes the reply input at expiry without claiming a disposition', async () => {
  vi.useFakeTimers()
  try {
    const ask: BotMessage = { ...report, id: 'ask', from: 'agent:worker', kind: 'ask', about: [] }
    await render(<BotTimelineMessage message={toTimelineMessage(ask)} remote={ask} grouped={false} readOnly={false}
      todo={{ id: 'todo', kind: 'ask', title: '确认', source_id: ask.id, bot_id: 'lead', conversation_id: ask.conversation_id, message_id: ask.id,
        created_at: 1, deadline: Date.now() + 3_000, action: { type: 'reply', object_id: ask.id } }}
      onReply={vi.fn()} onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />)
    expect(el.textContent).toContain('1 分后过期')
    expect(el.querySelector('[aria-label="回答"]')).not.toBeNull()
    await act(async () => vi.advanceTimersByTime(3_000))
    expect(el.querySelector('[aria-label="回答"]')).toBeNull()
    expect(el.querySelector('.bc-message-card .bc-fine:last-child')?.textContent).toBe('已过期')
    expect(el.textContent).not.toMatch(/已提醒负责人|已关闭/)
  } finally { vi.useRealTimers() }
})

it.each([
  ['reminded', undefined, false, '已过期 · 已提醒负责人'],
  ['closed', undefined, false, '已过期 · 已关闭'],
  [undefined, 'stopped', false, '已叫停 · 已关闭'],
  [undefined, undefined, true, '已叫停 · 已关闭'],
] as const)('shows only the recorded ask disposition (%s, closed_reason=%s, stopped=%s)', async (expired_outcome, closed_reason, stopped, text) => {
  const ask: BotMessage = { ...report, id: 'ask', from: 'agent:worker', kind: 'ask', about: [], deadline: Date.now() + 300_000, expired_outcome, closed_reason }
  await render(<BotTimelineMessage message={toTimelineMessage(ask)} remote={ask} stopped={stopped} grouped={false} readOnly={false}
    onReply={vi.fn()} onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />)
  expect(el.querySelector('.bc-message-card .bc-fine:last-child')?.textContent).toBe(text)
  expect(el.querySelector('[aria-label="回答"]')).toBeNull()
})

it('uses the design’s tool names and exposes the original ids', async () => {
  const p = { project_ids: [], max_parallel: 0, helpers: [], pool_ids: [], tools: ['send', 'thread_read', 'plan_submit', 'delegate', 'steer', 'stop', 'order_delivery', 'constructor', 'work_get'], network: 'off' as const, auto_merge: false }
  await render(<BotPermissionFields value={{ version: 1, requested: p, effective: p, unsupported: [] }} projects={[]} />)
  expect([...el.querySelectorAll('.bc-permission-tools li')].map((item) => [item.textContent, item.getAttribute('data-tip')])).toEqual([
    ['发消息', 'send'], ['读线程', 'thread_read'], ['提交方案', 'plan_submit'], ['委派', 'delegate'],
    ['插话', 'steer'], ['叫停', 'stop'], ['排合并顺序', 'order_delivery'], ['constructor', 'constructor'], ['work_get', 'work_get'],
  ])
})

it('renders exact queue positions and idle time only from supplied fields', async () => {
  const now = Date.now()
  await render(<>
    <TaskPhase task={{ state: 'queued', phase: 'waiting_machine', machineQueuePos: 2 }} />
    <TaskPhase task={{ state: 'queued', phase: 'waiting_machine' }} />
    <TaskPhase task={{ state: 'done', phase: 'merge_queued', mergeQueuePos: 2 }} />
    <TaskPhase task={{ state: 'done', phase: 'merge_queued' }} />
    <TaskPhase task={{ state: 'running', phase: 'idle', idleSince: now - 300_000 }} />
    <TaskPhase task={{ state: 'running', phase: 'idle' }} />
    <TaskPhase task={{ state: 'running', phase: 'adapter_resync' }} />
  </>)
  expect([...el.querySelectorAll('.bc-work-status')].map((row) => row.textContent)).toEqual([
    '进行中 · 等机器 · 排 2', '进行中 · 等机器', '进行中 · 排队合并 · 第 2', '进行中 · 排队合并', '进行中 · 空闲 · 5 分', '进行中 · 空闲', '等你处理 · 需要处理',
  ])
  expect(el.querySelector('.bc-work-status:last-child')?.getAttribute('data-tip')).toBe('adapter_resync')
})

it('sorts remote team tasks by the shared category, including a todo after execution', async () => {
  await render(<BotTeam name="负责人" supervisor={false} remote limit={2} data={null}
    tasks={[
      { id: 'working', title: '运行', helper: 'codex', state: 'running', phase: 'verifying', updated_at: 1 },
      { id: 'failed', title: '失败任务', helper: 'codex', state: 'failed', agentId: 'a2', updated_at: 1 },
      { id: 'approval', title: '审批任务', helper: 'codex', state: 'done', phase: 'merge_queued', updated_at: 1 },
    ]} todos={[{ id: 'todo', kind: 'blocked_change', bot_id: 'lead', source_id: 'approval', created_at: 1 }]}
    onClose={vi.fn()} onTask={vi.fn()} onScene={vi.fn()} onProfile={vi.fn()} />)
  expect([...el.querySelectorAll('.bc-slot [data-task-category]')].map((row) => row.textContent)).toEqual([
    '等你处理 · 等待审查或确认', '失败', '进行中 · 检查中',
  ])
  expect(el.querySelector('.bc-slot[data-waiting]')?.textContent).toContain('审批任务')
})

it('leaves an unavailable pool track unfilled despite existing leases', async () => {
  await render(<QuotaTable pools={[{ id: 'backup', label: '备用池', source: 'account', state: 'unavailable',
    active_leases: 1, configured_limit: 2, effective_limit: 1, waiting_count: 0, config_version: 1 }]} />)
  expect(el.querySelector('.bc-pool-row .bc-meter')?.tagName).toBe('SPAN')
  expect(el.querySelector('.bc-pool-row small')?.textContent).toBe('不可用')
})

it.each([false, true])('does not render an empty Bot quota block (phone: %s)', async (phone) => {
  for (const supervisor of [true, false]) {
    await render(<BotTeam phone={phone} name="负责人" supervisor={supervisor} tasks={[]} data={null} remote limit={0}
      onClose={vi.fn()} onTask={vi.fn()} onScene={vi.fn()} onProfile={vi.fn()} />)
    expect(document.querySelector('.bc-team-body')).not.toBeNull()
    expect(document.querySelector('.bc-team-body [aria-label="额度"]')).toBeNull()
    expect(document.querySelector('.bc-team-body')?.textContent).not.toContain('额度')
  }
})

describe('read-only Bot memories', () => {
  const memory = (id: string, content: string) => ({ id, kind: 'lesson' as const, content, created_at: 1, updated_at: 1 })

  it('reads the first page on entry and only follows the opaque cursor on More', async () => {
    const memories = vi.spyOn(botApi, 'memories').mockResolvedValueOnce({ memories: [memory('a', '第一条\n保留换行')], next_cursor: 'a+/=', last_seq: 10 })
      .mockResolvedValueOnce({ memories: [memory('a', '第一条\n保留换行'), memory('b', '第二条')], last_seq: 11 })
    await render(<BotMemories id="lead" projects={[]} />)
    expect(memories).toHaveBeenCalledExactlyOnceWith('lead', { cursor: undefined })
    expect(el.querySelector('dd')?.textContent).toBe('第一条\n保留换行')
    expect(el.querySelector('textarea,input,[contenteditable]')).toBeNull()
    const more = el.querySelector('button')!
    expect(more.textContent).toBe('更多')
    await act(async () => more.click())
    expect(memories).toHaveBeenLastCalledWith('lead', { cursor: 'a+/=' })
    expect([...el.querySelectorAll('dd')].map((e) => e.textContent)).toEqual(['第一条\n保留换行', '第二条'])
    expect(el.querySelector('button')).toBeNull()
  })

  it('shows 无 for an empty page without offering creation', async () => {
    vi.spyOn(botApi, 'memories').mockResolvedValue({ memories: [], last_seq: 11 })
    await render(<BotMemories id="lead" projects={[]} />)
    expect(el.textContent).toBe('无')
    expect(el.querySelector('button')).toBeNull()
  })
})

it('opens the actual Bot message from note history and omits missing or legacy destinations', async () => {
  vi.spyOn(api, 'notes').mockResolvedValue({ notes: [
    { id: 'note', text: '记事', status: 'sent', updated_at: 1, created_at: 1, sends: [
      { conversation_id: 'actual-conversation', message_id: 'actual-message', at: 1 },
      { thread_id: 'old-thread', topic_id: 'old-topic', message_id: 'old-message', at: 1 },
      { conversation_id: '', message_id: 'unreachable', at: 1 },
    ] },
    { id: 'no-history', text: '无发送记录', status: 'sent', updated_at: 1, created_at: 1 },
  ] })
  botSession.state.enabled = true
  ui.state.notesOpen = true
  const jump = vi.fn()
  await render(<NotesDialog onMessage={jump} />)
  await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)) })
  const tab = Array.from(document.querySelectorAll<HTMLButtonElement>('[role=tab]')).find((b) => b.textContent?.startsWith('已发送'))!
  act(() => tab.click())
  const history = Array.from(document.querySelectorAll<HTMLButtonElement>('article button')).filter((b) => b.textContent?.startsWith('发到'))
  expect(history).toHaveLength(1)
  act(() => history[0].click())
  expect(jump).toHaveBeenCalledExactlyOnceWith('actual-conversation', 'actual-message')
  expect(ui.state.notesOpen).toBe(false)
})


it('renders a terminal undelivered receipt with the stop explanation and no sending label', async () => {
  const message: BotMessage = { ...report, from: 'user', kind: 'chat', about: [], to: ['agent:codex'],
    receipts: [{ recipient: 'agent:codex', authority: 'instruction', state: 'undelivered', reason: 'stopped' }] }
  await render(<BotTimelineMessage message={toTimelineMessage(message)} remote={message} grouped={false} readOnly
    onPlan={vi.fn()} onApprove={vi.fn()} onResult={vi.fn()} />)
  const receipt = el.querySelector('[data-receipt-state="undelivered"]')!
  expect(receipt.textContent).toContain('已叫停 · 未送达')
  expect(receipt.querySelector('[data-tip]')?.getAttribute('data-tip')).toBe('叫停时未确认送达')
  expect(el.textContent).not.toContain('发送中')
})

describe('model failure receipt', () => {
  const message: BotMessage = { ...report, from: 'user', kind: 'chat', about: [], to: ['bot:lead'],
    receipts: [{ recipient: 'bot:lead', authority: 'instruction', state: 'delivered' }] }
  const failure = { recipient: 'bot:lead', turnNo: 2, retryable: true }
  const draw = (modelFailure: typeof failure & { reason?: NonNullable<BotMessage['model_failure']>['reason']; cause?: ModelFailureCause; httpStatus?: number; retryAttempt?: number; retryExhausted?: boolean; onRetry?: () => Promise<void>; onTeam?: () => void; onModelSettings?: () => void }, remote = message) =>
    render(<BotTimelineMessage message={toTimelineMessage(remote)} remote={remote} grouped={false} readOnly={false}
      modelFailure={modelFailure} onPlan={vi.fn()} onApprove={vi.fn()} onResult={vi.fn()} />)

  it('retries once in place, then returns the original receipt to delivery and reply labels', async () => {
    let accept!: () => void
    const onRetry = vi.fn(() => new Promise<void>((resolve) => { accept = resolve }))
    await draw({ ...failure, onRetry })
    expect(el.querySelectorAll('.bc-user-bubble')).toHaveLength(1)
    expect(el.querySelectorAll('.bc-receipt')).toHaveLength(1)
    expect(el.querySelector('.bc-bot-message, .bc-event')).toBeNull()
    expect(el.textContent).toContain('未回复 · 模型调用失败')
    expect(el.textContent).toContain('重试会继续处理原消息，不用再发一遍')
    expect(el.textContent).not.toContain('可能已部分执行')
    expect(onRetry).not.toHaveBeenCalled()
    const button = el.querySelector('button')!
    expect(button.textContent).toBe('重试')
    act(() => { button.click(); button.click() })
    expect(button.disabled).toBe(true)
    expect(button.textContent).toBe('正在重试…')
    expect(onRetry).toHaveBeenCalledTimes(1)
    await act(async () => accept())
    expect(el.querySelector('button')).toBeNull()
    expect(el.textContent).toContain('已送达')
    await draw({ ...failure, onRetry }, { ...message, receipts: [{ ...message.receipts[0], state: 'replied' }] })
    expect(el.textContent).toContain('已回复')
    expect(el.textContent).not.toContain('模型调用失败')
  })

  it('shows an unconfirmed model outcome without any replay action', async () => {
    await draw({ ...failure, reason: 'model_unconfirmed', retryable: false, onRetry: vi.fn(), onTeam: vi.fn() })
    const receipt = el.querySelector('.bc-model-failure')!
    expect(receipt.querySelector('span')!.textContent).toBe('上次模型请求的结果未确认，未自动重试。')
    expect(receipt.querySelector('button')).toBeNull()
  })

  it('does not say retries were exhausted when a rate-limit wait was interrupted', async () => {
    await draw({ ...failure, cause: 'rate_limited', httpStatus: 429, onRetry: vi.fn() })
    act(() => el.querySelector<HTMLButtonElement>('.bc-model-failure-toggle')!.click())
    expect(el.querySelector('.bc-model-failure-detail')!.textContent).toContain('模型服务限制了请求速度')
    expect(el.textContent).not.toContain('已自动重试仍未成功')
  })

  it('distinguishes the per-turn limit from a model service failure', async () => {
    await draw({ ...failure, reason: 'model_limit', onRetry: vi.fn() })
    expect(el.textContent).toContain('未回复 · 本轮模型调用达到上限')
    expect(el.textContent).not.toContain('模型调用失败')
  })

  it.each([
    ['upstream_error', 502, '模型调用失败 · 上游返回 502'],
    ['timeout', 504, '模型调用失败 · 请求超时（504）'],
    ['timeout', undefined, '模型调用失败 · 请求超时'],
    ['rate_limited', 429, '模型调用失败 · 请求过于频繁'],
    ['model_unavailable', 404, '模型调用失败 · 模型不可用'],
    ['context_too_long', 400, '模型调用失败 · 内容超出模型上限'],
    ['bad_request', 400, '模型调用失败 · 请求被拒绝（400）'],
    ['network', undefined, '模型调用失败 · 网络连接失败'],
    ['stream_error', undefined, '模型调用失败 · 返回中断'],
  ] as const)('names the %s cause (%s) with details behind a disclosure', async (cause, httpStatus, text) => {
    await draw({ ...failure, cause, httpStatus, onRetry: vi.fn() })
    expect(el.querySelector('.bc-model-failure > span')!.textContent).toBe(`未回复 · ${text}`)
    const toggle = el.querySelector<HTMLButtonElement>('.bc-model-failure-toggle')!
    expect(toggle.textContent).toBe('详情')
    expect(toggle.getAttribute('aria-expanded')).toBe('false')
    expect(el.querySelector('.bc-model-failure-detail')).toBeNull()
    act(() => toggle.click())
    expect(toggle.getAttribute('aria-expanded')).toBe('true')
    const detail = el.querySelector('.bc-model-failure-detail')!
    expect(detail.id).toBe(toggle.getAttribute('aria-controls'))
    expect(detail.textContent).toContain('重试会继续处理原消息，不用再发一遍')
    act(() => toggle.click())
    expect(el.querySelector('.bc-model-failure-detail')).toBeNull()
    expect(el.querySelector('.bc-model-failure')!.getAttribute('data-cause')).toBe(cause)
    expect(el.querySelector('.bc-model-failure button:not(.bc-model-failure-toggle)')!.textContent).toBe('重试')
  })

  it('falls back to the generic label for a failure recorded before causes', async () => {
    await draw({ ...failure, onRetry: vi.fn() })
    expect(el.querySelector('.bc-model-failure > span')!.textContent).toBe('未回复 · 模型调用失败')
    expect(el.querySelector('.bc-model-failure-toggle')).toBeNull()
    expect(el.querySelector('.bc-model-failure')!.hasAttribute('data-cause')).toBe(false)
  })

  it('ignores a cause code it does not know', async () => {
    await draw({ ...failure, cause: 'https://evil.example' as never, onRetry: vi.fn() })
    expect(el.querySelector('.bc-model-failure > span')!.textContent).toBe('未回复 · 模型调用失败')
    expect(el.textContent).not.toContain('evil')
  })

  it('keeps the reason label when Core also sent a cause', async () => {
    await draw({ ...failure, reason: 'model_limit', cause: 'upstream_error', httpStatus: 502 })
    expect(el.textContent).toContain('未回复 · 本轮模型调用达到上限')
    expect(el.textContent).not.toContain('502')
  })

  it.each(['auth_failed', 'quota_exhausted'] as const)('opens model settings for %s instead of retrying', async cause => {
    const onModelSettings = vi.fn(), onRetry = vi.fn()
    await draw({ ...failure, retryable: false, cause, onModelSettings, onRetry })
    const receipt = el.querySelector('.bc-model-failure')!
    expect(receipt.querySelector('span')!.textContent).toBe('未回复 · 模型拒绝了请求')
    const buttons = receipt.querySelectorAll('button')
    expect(buttons).toHaveLength(1)
    expect(buttons[0].textContent).toBe('打开模型设置')
    act(() => buttons[0].click())
    expect(onModelSettings).toHaveBeenCalledOnce()
    expect(onRetry).not.toHaveBeenCalled()
  })

  it('shows retry progress without controls, then a reason and one retry action', async () => {
    const onRetry = vi.fn()
    await draw({ ...failure, retryable: false, retryAttempt: 2, onRetry })
    const receipt = () => el.querySelector('.bc-model-failure')!
    expect(receipt().querySelector('span')!.textContent).toBe('模型暂时没响应，正在重试（2/3）')
    expect(receipt().querySelector('button')).toBeNull()
    await draw({ ...failure, retryExhausted: true, cause: 'upstream_error', httpStatus: 502, onRetry })
    expect(receipt().querySelector('span')!.textContent).toBe('未回复 · 模型调用失败')
    expect(receipt().querySelector('p')!.textContent).toBe('上游返回 502。')
    expect(receipt().querySelectorAll('button')).toHaveLength(1)
    expect(receipt().querySelector('button')!.textContent).toBe('重试')
  })

  it('lets a retry be tried again after the request itself fails', async () => {
    const onRetry = vi.fn().mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce(undefined)
    await draw({ ...failure, cause: 'network', onRetry })
    const button = () => el.querySelector<HTMLButtonElement>('.bc-model-failure button:not(.bc-model-failure-toggle)')!
    await act(async () => button().click())
    expect(el.querySelector('[role=status]')!.textContent).toBe('重试未完成，请稍后再试')
    expect(button().disabled).toBe(false)
    expect(button().textContent).toBe('重试')
    await act(async () => { button().click(); button().click() })
    expect(onRetry).toHaveBeenCalledTimes(2)
    expect(el.querySelector('.bc-model-failure')).toBeNull()
  })

  it('shows only the team action for unsafe replay', async () => {
    const onTeam = vi.fn(), onRetry = vi.fn()
    await draw({ ...failure, retryable: false, onTeam, onRetry })
    expect(el.querySelectorAll('.bc-receipt')).toHaveLength(1)
    expect(el.querySelector('.bc-bot-message, .bc-event')).toBeNull()
    expect(el.textContent).toContain('未回复 · 模型调用失败 · 可能已部分执行')
    const button = el.querySelector('button')!
    expect(button.textContent).toBe('查看团队')
    act(() => button.click())
    expect(onTeam).toHaveBeenCalledTimes(1)
    expect(onRetry).not.toHaveBeenCalled()
  })

  it.each(['lead', 'sup'])('binds the %s receipt to the original message and opens the team for an unsafe failure', async (id) => {
    const bot: Bot = { id, kind: id === 'sup' ? 'supervisor' : 'lead', name: 'Sous', avatar: { kind: 'initial', value: 'S' },
      persona: '', profile_version: 1, perm_version: 1 }
    const remote: BotConversation = { id: 'c', kind: 'main', bot_id: id, title: bot.name, archived: false, read_only: false,
      updated_at: 1, last_message_seq: 3, unread_count: 0, needs_user_count: 0, running_count: 0 }
    const conversation = botConversation(remote, { [id]: bot }, [])
    const onTeam = vi.fn()
    const request = vi.spyOn(botApi, 'retryMessage').mockResolvedValue({ turn_no: 2 })
    const send = vi.spyOn(botApi, 'send')
    vi.spyOn(botApi, 'conversation').mockResolvedValue({ conversation: remote, bot, children: [], last_seq: 3 })
    let retryable = false
    vi.spyOn(botApi, 'messages').mockImplementation(async () => ({ last_seq: 3, parts: [], messages: [{ ...message,
      receipts: [{ ...message.receipts[0], recipient: `bot:${id}` }], model_failure: { turn_no: 2, retryable, reason: 'tool_arguments' } }] }))
    await render(<ChatPanel conversation={conversation} tasks={[]} teamOpen={false} onTeam={onTeam} onBack={vi.fn()} onProfile={vi.fn()}
      onTask={vi.fn()} onPlan={vi.fn()} onResult={vi.fn()} onApprove={vi.fn()} onArchive={vi.fn()} onLocate={vi.fn()}
      plans={[]} todos={[]} focusInput={0} backLabel="返回" />)
    const button = () => el.querySelector<HTMLButtonElement>('.bc-model-failure button:not(.bc-model-failure-toggle)')!
    const label = () => el.querySelector('.bc-model-failure span')?.textContent
    expect(label()).toBe('未回复 · 工具参数无效 · 可能已部分执行')
    expect(button().textContent).toBe('查看团队')
    act(() => button().click())
    expect(onTeam).toHaveBeenCalledTimes(1)
    expect(request).not.toHaveBeenCalled()
    retryable = true
    await act(async () => botSession.latest(remote.id, true))
    expect(label()).toBe('未回复 · 工具参数无效')
    expect(button().textContent).toBe('重试')
    expect(el.querySelectorAll('.bc-receipt')).toHaveLength(1)
    expect(el.querySelector('.bc-bot-message, .bc-event')).toBeNull()
    await act(async () => button().click())
    expect(request).toHaveBeenCalledExactlyOnceWith(remote.id, message.id, 2)
    expect(send).not.toHaveBeenCalled()
    expect(el.querySelectorAll('.bc-user-bubble')).toHaveLength(1)
    expect(el.querySelector('.bc-model-failure')).toBeNull()
    expect(el.querySelector('[data-receipt-state="delivered"]')).not.toBeNull()
  })

  it('keeps errors local without showing backend details', async () => {
    const onRetry = vi.fn().mockRejectedValue(new Error('private upstream diagnostic'))
    await draw({ ...failure, onRetry })
    const button = el.querySelector('button')!
    await act(async () => button.click())
    expect(el.querySelector('[role=status]')?.textContent).toBe('重试未完成，请稍后再试')
    expect(el.textContent).not.toContain('private upstream diagnostic')
    expect(button.disabled).toBe(false)
  })
})

it('folds child runtime logs without Markdown or a summary projection', async () => {
  const message: BotMessage = { ...report, from: 'system', kind: 'info', about: [], body: '', presentation: 'run_log',
    run_log: 'Warning: **literal**\nError: example' }
  await render(<BotTimelineMessage message={toTimelineMessage(message)} remote={message} grouped={false} readOnly
    onPlan={vi.fn()} onApprove={vi.fn()} onResult={vi.fn()} />)
  const details = el.querySelector('details.bc-run-log')!
  expect(details.hasAttribute('open')).toBe(false)
  expect(details.querySelector('summary')?.textContent).toBe('运行日志 · 2 行')
  expect(details.querySelector('pre')?.textContent).toBe(message.run_log)
})


it('opens the resend picker without taking action until a recipient is chosen', async () => {
  const choose = vi.fn()
  const message: BotMessage = { ...report, from: 'user', kind: 'chat', about: [], to: ['agent:codex'],
    receipts: [{ recipient: 'agent:codex', authority: 'instruction', state: 'undelivered', reason: 'stopped' }] }
  await render(<BotTimelineMessage message={toTimelineMessage(message)} remote={message} grouped={false} readOnly
    resendRows={[{ id: 'lead', name: '项目负责人', choose }]} onPlan={vi.fn()} onApprove={vi.fn()} onResult={vi.fn()} />)
  const trigger = el.querySelector<HTMLButtonElement>('button.bc-resend')!
  expect(trigger.textContent).toBe('发给…')
  await act(async () => trigger.click())
  const list = document.querySelector<HTMLElement>('.bc-recipient-popup [role=listbox]')!
  expect(list.textContent).toContain('项目负责人')
  expect(choose).not.toHaveBeenCalled()
  await act(async () => list.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true })))
  expect(choose).toHaveBeenCalledTimes(1)
})
