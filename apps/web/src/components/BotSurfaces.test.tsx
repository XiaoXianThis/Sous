import { act, type ReactNode } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../lib/api'
import { ui } from '../lib/app'
import { botApi, type BotMessage, type BotTeamItem } from '../lib/bot-api'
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
