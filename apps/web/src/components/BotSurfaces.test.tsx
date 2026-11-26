import { act, type ReactNode } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../lib/api'
import { ui } from '../lib/app'
import { botApi, type BotMessage, type BotTeamItem } from '../lib/bot-api'
import { latestTaskReport, taskAnchors, taskFollowUp, taskOf } from '../lib/bot-result'
import { botSession } from '../lib/bot-session'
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

it('groups cards with ordinary Bot messages and keeps handoff markers outside the jump target', async () => {
  const ask: BotMessage = { ...report, id: 'ask', kind: 'ask', about: [], handoff: { by: 'sup', original_message_id: 'first' } }
  const plan: BotMessage = { ...report, id: 'plan', kind: 'info', presentation: 'todo', about: [{ type: 'plan', id: 'p' }] }
  const delegate: BotMessage = { ...report, id: 'delegate', kind: 'delegate', to: ['agent:codex'], body: '检查导航', about: [], quote: { message_id: 'first', body: '先看首页', attachments: [] } }
  const event: BotMessage = { ...report, id: 'event', kind: 'info', presentation: 'event', about: [] }
  const jump = vi.fn()
  await render(<>{[ask, report, plan, delegate, event].map((m) => <BotTimelineMessage key={m.id} message={toTimelineMessage(m)} remote={m}
    grouped={m !== ask} readOnly supervisorMain="main" onJump={jump} onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />)}</>)
  for (const m of [ask, report, plan, delegate]) expect(isBotTimelineRow(m)).toBe(true)
  expect(isBotTimelineRow(event)).toBe(false)
  expect(el.querySelectorAll('.bc-bot-message')).toHaveLength(4)
  expect(el.querySelectorAll('.bc-bot-message .bc-avatar')).toHaveLength(1)
  const askRow = el.querySelector('[data-locate="ask"]')!
  expect(askRow.querySelector('.bc-handoff')).toBeNull()
  const handoff = askRow.previousElementSibling as HTMLButtonElement
  expect(handoff.classList.contains('bc-handoff')).toBe(true)
  act(() => handoff.click())
  expect(jump).toHaveBeenCalledExactlyOnceWith('main', 'first')
  expect(el.querySelector('.bc-delegate blockquote')?.textContent).toContain('先看首页')
  expect(el.querySelector('[data-locate="delegate"] .bc-delegate')?.textContent).toContain('codex')
})

describe('one card per task', () => {
  const delegate: BotMessage = { ...report, id: 'd', seq: 1, kind: 'delegate', to: ['helper:codex'], body: '在根目录创建 hello.txt，内容为 hello',
    summary: '创建 hello.txt', about: [{ type: 'task', id: 't1' }] }
  const done: BotMessage = { ...report, id: 'r', seq: 2, from: 'system', to: ['bot:lead'], presentation: 'event',
    body: '助手任务「创建 hello.txt」：已完成\n\n改动 1 个文件。', summary: '已写入 hello', about: [{ type: 'task', id: 't1' }] }

  async function timeline(messages: BotMessage[], onLocate = vi.fn(), state?: BotTeamItem['state'], blocked = false, finished: BotTeamItem['state'] = 'done') {
    const anchors = taskAnchors(messages)
    await render(<>{messages.map((m) => {
      const followUp = taskFollowUp(m, anchors)
      const anchored = m.kind === 'delegate' && !followUp ? taskOf(m) : undefined
      return <BotTimelineMessage key={m.id} message={toTimelineMessage(m)} remote={m} grouped={false} readOnly
        followUp={followUp} followUpTask={followUp && state ? { state } : undefined} onLocate={onLocate} report={anchored ? latestTaskReport(messages, anchored) : undefined}
        followUpTodo={followUp && blocked ? { id: 'todo', kind: 'blocked_work', source_id: 't1', bot_id: 'lead', title: m.summary, created_at: 1 } : undefined}
        task={anchored ? { id: anchored, helper: 'codex', title: '创建 hello.txt', state: 'running', updated_at: 1, phase: 'idle' } : undefined}
        result={anchored || followUp ? { ...task, id: 't1', task_id: 't1', state: finished, file_count: 1 } : undefined}
        onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />
    })}</>)
  }

  it('renders a delegate and its report as one card, with the report as a locating event line', async () => {
    const onLocate = vi.fn()
    await timeline([delegate, done], onLocate)
    expect(el.querySelectorAll('.bc-delegate, .bc-message-card')).toHaveLength(1)
    const card = el.querySelector('[data-locate="d"] .bc-delegate')!
    expect(card.textContent).toContain('创建 hello.txt')
    expect(card.querySelector('.bc-task-done')?.textContent).toContain('已写入 hello')
    expect(card.querySelector('.bc-file-count')?.textContent).toBe('1 文件')
    expect(card.querySelector('details.bc-brief')?.hasAttribute('open')).toBe(false)
    const line = el.querySelector<HTMLButtonElement>('[data-locate="r"] .bc-event button')!
    expect(line.textContent?.trim()).toBe('完成 · 已写入 hello')
    act(() => line.click())
    expect(onLocate).toHaveBeenCalledExactlyOnceWith('d')
    expect(isBotTimelineRow(done, undefined, 'd')).toBe(false)
  })

  it('labels a follow-up by the live task state and leaves the reason to an open blocked-work todo', async () => {
    const blockedReport = { ...done, summary: '隔离环境里找不到验收命令' }
    await timeline([delegate, blockedReport], vi.fn(), 'blocked', true)
    expect(el.querySelector('[data-locate="r"] .bc-event button')?.textContent).toBe('等你处理')
    act(() => root.unmount())
    root = createRoot(el)
    await timeline([delegate, blockedReport], vi.fn(), 'failed')
    expect(el.querySelector('[data-locate="r"] .bc-event button')?.textContent).toBe('失败 · 隔离环境里找不到验收命令')
    act(() => root.unmount())
    root = createRoot(el)
    await timeline([delegate, blockedReport], vi.fn(), 'running')
    expect(el.querySelector('[data-locate="r"] .bc-event button')?.textContent).toBe('进行中 · 隔离环境里找不到验收命令')
  })

  it.each([
    ['merged', '已合并到项目'], ['cancelled', '助手已叫停。'], ['discarded', '已丢弃'],
  ] as const)('uses finished-team state for a %s follow-up even with a stale todo', async (state, summary) => {
    await timeline([delegate, { ...done, summary }], vi.fn(), undefined, true, state)
    const line = el.querySelector('[data-locate="r"] .bc-event button')
    expect(line?.textContent?.trim()).toBe(`完成 · ${summary}`)
    expect(line?.querySelector('svg')).not.toBeNull()
  })

  it('shows the live status on the anchored card while the task runs', async () => {
    await timeline([delegate])
    expect(el.querySelectorAll('.bc-delegate')).toHaveLength(1)
    expect(el.querySelector('.bc-delegate .bc-work-status')?.textContent).toBe('空闲')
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

it('folds a long result body without truncating it and expands on demand', async () => {
  const body = Array.from({ length: 20 }, (_, i) => `第 ${i + 1} 行`).join('\n\n')
  const long: BotMessage = { ...report, body }
  await render(<BotTimelineMessage message={toTimelineMessage(long)} remote={long} result={task} grouped={false} readOnly
    onResult={vi.fn()} onPlan={vi.fn()} onApprove={vi.fn()} />)
  const fold = el.querySelector('.bc-fold')!
  expect(el.querySelector('.line-clamp-2')).toBeNull()
  expect(fold.hasAttribute('data-open')).toBe(false)
  expect(fold.textContent).toContain('第 20 行')
  const toggle = fold.querySelector<HTMLButtonElement>('.bc-fold-toggle')!
  expect(toggle.textContent).toBe('展开')
  act(() => toggle.click())
  expect(fold.hasAttribute('data-open')).toBe(true)
  expect(toggle.textContent).toBe('收起')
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
    '等机器 · 排 2', '等机器', '排队合并 · 第 2', '排队合并', '空闲 · 5 分', '空闲', '需要处理',
  ])
  expect(el.querySelector('.bc-work-status:last-child')?.getAttribute('data-tip')).toBe('adapter_resync')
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
