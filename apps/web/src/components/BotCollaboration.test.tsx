import { act, type ReactNode } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { api } from '../lib/api'
import type { BotCollaboration, BotCollaborationDetail, BotCollaborationMessage, BotCollaborationQuestion } from '../lib/bot-api'
import { collaborationQuestionTime, collaborationStopReason, collaborationSummaryGroups } from '../lib/bot-collaboration'
import { CollaborationBubble, CollaborationEntry, CollaborationFooter, CollaborationQueueRows, CollaborationQuestionTimer, CollaborationSummaries, CollaborationThread } from './BotCollaboration'
import ConfirmAction from './ConfirmAction'

vi.mock('motion/react', async (original) => ({ ...await original<typeof import('motion/react')>(), useReducedMotion: () => true }))

;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true
let el: HTMLDivElement
let root: Root
beforeEach(() => {
  el = document.createElement('div'); document.body.append(el); root = createRoot(el)
})
afterEach(() => { act(() => root.unmount()); el.remove(); vi.restoreAllMocks(); vi.useRealTimers() })
const render = (view: ReactNode) => act(async () => root.render(view))
const now = 1_800_000_000_000
const item: BotCollaboration = { id: 'c', participants: ['a', 'b'], topic: '导航', started_at: now, read_only: false }
const owner = { id: 'a', name: '官网', conversationId: 'lead-a' }
const message: BotCollaborationMessage = { id: 'm', collaboration_id: 'c', seq: 1, sender: 'a', recipient: 'b', intent: 'ask', body: '可以复用 **组件** 吗？', summary: '复用组件', created_at: now, state: 'superseded' }
const detail: BotCollaborationDetail = { collaboration: item, messages: [message], events: [] }

it.each([
  ['closed', '已完成'], ['pair_turn_limit', '已到 12 轮上限'],
  ['no_progress', '连续 3 轮没有进展，已停止并通知上级'], ['hourly_limit', '本小时自动轮数已用完'],
  ['user_stopped', '已叫停'], ['future', '已结束'], [undefined, '已结束'],
])('maps %s to the fixed stop label', (reason, label) => expect(collaborationStopReason(reason)).toBe(label))

it('preserves both superseded and expired bodies and labels only an ask', async () => {
  await render(<><CollaborationBubble sender={{ name: '官网' }} message={message} />
    <CollaborationBubble sender={{ name: '设计系统' }} message={{ ...message, body: '旧告知内容', intent: 'tell', state: 'expired' }} /></>)
  expect(el.querySelectorAll('.bc-avatar')).toHaveLength(2)
  expect([...el.querySelectorAll('.bc-collab-muted')].map((node) => node.textContent)).toEqual([
    '提问可以复用 组件 吗？· 已被更新', '旧告知内容· 已过期',
  ])
  expect(el.querySelector('.bc-bubble strong')?.textContent).toBe('组件')
})

it('groups only adjacent exchanges, then expands to navigable summary rows', async () => {
  const rows = Array.from({ length: 3 }, (_, i) => ({ ...message, id: `m-${i}`, seq: i + 1, summary: `摘要 ${i + 1}` }))
  const data = [{ ...detail, messages: rows }]
  expect(collaborationSummaryGroups(data, [{ at: now, seq: 2.5 }]).map((g) => g.length)).toEqual([2, 1])
  const [group] = collaborationSummaryGroups(data, [])
  expect(group).toHaveLength(3)
  const open = vi.fn()
  await render(<CollaborationSummaries rows={group} name={(id) => id === 'a' ? '官网' : '设计系统'} onOpen={open} />)
  const trigger = el.querySelector<HTMLButtonElement>('[aria-expanded]')!
  const list = document.getElementById(trigger.getAttribute('aria-controls')!)!
  expect(trigger.textContent).toBe('官网 ↔ 设计系统 协作中 · 3 条往来')
  expect(list.hidden).toBe(true)
  act(() => trigger.click())
  expect(trigger.getAttribute('aria-expanded')).toBe('true')
  expect(list.hidden).toBe(false)
  expect([...list.querySelectorAll('button')].map((b) => b.textContent)).toEqual(rows.map((r) => `官网 → 设计系统：${r.summary}`))
  act(() => list.querySelector('button')!.click())
  expect(open).toHaveBeenCalledWith('c', 'a', 'm-0')
  expect(el.textContent).not.toContain(message.body)
})

const meetingStart = new Date(2026, 0, 8, 9, 30).getTime()
const meetingEnd = new Date(2026, 0, 9, 10, 45).getTime()
const singleMeeting = { ...item, participants: ['a'], started_at: meetingStart, legacy_thread_id: 'old', read_only: true }

it('keeps both legacy titles and shows the ended and read-only suffixes', async () => {
  await render(<><CollaborationEntry item={{ ...singleMeeting, ended_at: meetingEnd }} onOpen={vi.fn()} />
    <CollaborationEntry item={singleMeeting} onOpen={vi.fn()} /></>)
  expect([...el.querySelectorAll('button')].map((node) => node.textContent)).toEqual(['↔ 旧会议：导航 · 已结束', '↔ 旧会议：导航 · 只读'])
})

it.each([
  [meetingStart, meetingEnd, '未命名会议（1月8日）'], [undefined, meetingEnd, '未命名会议（1月9日）'], [undefined, undefined, '未命名会议'],
])('uses the available date for an untitled legacy meeting (%s, %s)', async (started_at, ended_at, title) => {
  await render(<CollaborationEntry item={{ ...singleMeeting, topic: ' ', started_at, ended_at }} onOpen={vi.fn()} />)
  expect(el.querySelector('.bc-ell')?.textContent).toBe(`↔ 旧会议：${title}`)
})

it('distinguishes same-title legacy meetings by their full tooltip time ranges', async () => {
  await render(<><CollaborationEntry item={{ ...singleMeeting, ended_at: meetingEnd }} onOpen={vi.fn()} />
    <CollaborationEntry item={{ ...singleMeeting, started_at: meetingEnd }} onOpen={vi.fn()} /></>)
  expect([...el.querySelectorAll('button')].map((node) => node.getAttribute('data-tip'))).toEqual([
    '导航\n2026年1月8日 09:30 – 2026年1月9日 10:45', '导航\n2026年1月9日 10:45 起',
  ])
})

it.each([undefined, now + 60_000])('shows an hourly pause without marking the thread ended (%s)', async (resume_at) => {
  const paused: BotCollaboration = { ...item, paused_reason: 'hourly_quota', resume_at }
  await render(<><CollaborationEntry item={paused} peer="设计系统" onOpen={vi.fn()} />
    <CollaborationThread item={paused} owner={owner} detail={detail} peer="设计系统" bots={{}} onBack={vi.fn()} onOwner={vi.fn()} onStop={vi.fn()} /></>)
  expect(el.querySelector('.bc-collab-entry')?.textContent).toContain('· 已暂停')
  expect(el.querySelector('.bc-collab-running, form')).toBeNull()
  const footer = el.querySelector('.bc-collab-footer')!
  expect(footer.querySelector('p')?.textContent).toMatch(resume_at ? /^本小时自动轮数已用完，已暂停 · \d{2}:\d{2} 后继续$/ : /^本小时自动轮数已用完，已暂停$/)
  expect(footer.querySelector('time')?.dateTime).toBe(resume_at ? new Date(resume_at).toISOString() : undefined)
  expect(footer.querySelector<HTMLButtonElement>('button')?.disabled).toBe(false)
})

it('confirms only the selected collaboration once and waits for the ended snapshot', async () => {
  let resolve!: () => void
  const onStop = vi.fn(() => new Promise<void>((done) => { resolve = done }))
  const show = (row: BotCollaboration) => render(<><CollaborationFooter item={row} onStop={onStop} /><ConfirmAction /></>)
  const open = () => el.querySelector<HTMLButtonElement>('.bc-collab-footer button')!
  const dialog = () => document.querySelector<HTMLElement>('.bc-confirm')
  const button = (text: string) => [...dialog()!.querySelectorAll('button')].find((b) => b.textContent === text)!
  await show(item)
  await act(async () => open().click())
  expect(dialog()?.textContent).toContain('叫停这条协作？')
  expect(dialog()?.textContent).toContain('其他协作和已派出的任务不会停止。')
  await act(async () => button('取消').click())
  expect(dialog()).toBeNull()
  expect(onStop).not.toHaveBeenCalled()
  await act(async () => open().click())
  await act(async () => { const submit = button('叫停'); submit.click(); submit.click() })
  expect(onStop).toHaveBeenCalledExactlyOnceWith(item.id)
  expect(open().disabled).toBe(true)
  expect(el.textContent).not.toContain('已叫停')
  await act(async () => resolve())
  expect(el.textContent).not.toContain('已叫停')
  await show({ ...item, read_only: true, ended_at: now, stop_reason: 'user_stopped' })
  expect(open()).toBeNull()
  expect(el.textContent).toContain('已叫停')
})

it('uses separate targets for the supervisor back arrow and the sender breadcrumb', async () => {
  const back = vi.fn(), home = vi.fn()
  await render(<CollaborationThread item={item} owner={owner} detail={detail} peer="设计系统" bots={{}} backLabel="返回主管" onBack={back} onOwner={home} onStop={vi.fn()} />)
  act(() => el.querySelector<HTMLButtonElement>('[data-back]')!.click())
  expect(back).toHaveBeenCalledOnce()
  expect(home).not.toHaveBeenCalled()
  act(() => el.querySelector<HTMLButtonElement>('.bc-crumbs button')!.click())
  expect(back).toHaveBeenCalledOnce()
  expect(home).toHaveBeenCalledOnce()
})

it('renders an unavailable sender as non-interactive breadcrumb text', async () => {
  await render(<CollaborationThread item={item} owner={{ ...owner, conversationId: '' }} detail={detail} peer="设计系统" bots={{}} backLabel="返回主管" onBack={vi.fn()} onOwner={vi.fn()} onStop={vi.fn()} />)
  expect(el.querySelector('.bc-crumbs')?.textContent).toContain('官网')
  expect(el.querySelector('.bc-crumbs :is(button,a), .bc-collab-footer a')).toBeNull()
  expect(el.querySelector('[data-back]')?.getAttribute('aria-label')).toBe('返回主管')
})

const question: BotCollaborationQuestion = { id: 'm', conversation_id: 'lead-a', from: 'a', to: 'b', holder_layer: 'lead', status: 'open', updated_at: now, created_at: now, deadline: now + 120_000 }
it('updates the countdown and warns only strictly under two minutes', async () => {
  vi.useFakeTimers(); vi.setSystemTime(now)
  expect(collaborationQuestionTime({ ...question, deadline: now + 8 * 60_000 }, now)).toEqual({ text: '在负责人 · 剩 8 分钟', warning: false })
  await render(<CollaborationQuestionTimer question={question} />)
  expect(el.textContent).toBe('在负责人 · 剩 2 分钟')
  expect(el.querySelector('.bc-collab-warning')).toBeNull()
  act(() => { vi.advanceTimersByTime(1_000) })
  expect(el.querySelector('.bc-collab-warning')?.textContent).toBe('在负责人 · 剩 2 分钟')
  await render(<CollaborationQuestionTimer question={{ ...question, holder_layer: 'supervisor', deadline: Date.now() + 25 * 60_000 }} />)
  expect(el.textContent).toBe('在主管 · 剩 25 分钟')
  await render(<CollaborationQuestionTimer question={{ ...question, holder_layer: 'user' }} />)
  expect(el.textContent).toBe('')
})

it('hides empty queues and warns at 40 without adding a meter', async () => {
  await render(<CollaborationQueueRows rows={[{ id: 'a', name: '官网', count: 0 }, { id: 'b', name: '设计系统', count: 39 }, { id: 'c', name: '帮助', count: 40 }]} />)
  expect(el.textContent).not.toContain('官网')
  expect(el.textContent).toContain('待处理 · 设计系统39/50')
  expect(el.querySelectorAll('.bc-collab-warning')).toHaveLength(1)
  expect(el.querySelector('.bc-collab-warning')?.textContent).toBe('40/50')
  expect(el.querySelector('meter')).toBeNull()
})

it.each(['active', 'ended', 'legacy'] as const)('renders the %s thread without a composer', async (mode) => {
  const old = vi.spyOn(api, 'messages').mockResolvedValue({ messages: [{ ...message, role: 'assistant', content: '历史原文', thread_id: 'old' }], last_seq: 1 })
  const row = mode === 'active' ? item : { ...item, read_only: true, ended_at: now + 60_000, stop_reason: 'user_stopped', ...(mode === 'legacy' ? { legacy_thread_id: 'old' } : {}) }
  const onOwner = vi.fn()
  await render(<CollaborationThread item={row} owner={owner} detail={detail} peer="设计系统" bots={{}} onBack={vi.fn()} onOwner={onOwner} onStop={vi.fn()} />)
  expect(el.querySelector('form, textarea, [aria-label="发送"]')).toBeNull()
  expect(el.querySelector('.bc-crumbs')?.textContent).toBe(`官网›与 设计系统 协作${mode === 'legacy' ? '旧会议' : ''}`)
  const footer = el.querySelector('.bc-collab-footer')!
  if (mode === 'active') {
    expect(footer.querySelector('a')).toBeNull()
    expect(footer.querySelector('button')?.textContent).toBe('叫停协作')
    expect(footer.textContent).toContain('只叫停这条协作。')
  } else {
    expect(footer.textContent).toContain('协作已结束 · 已叫停 · ')
    expect(footer.querySelector('time')?.dateTime).toBe(new Date(now + 60_000).toISOString())
    expect(footer.querySelector('button, a')).toBeNull()
  }
  if (mode === 'legacy') { expect(old).toHaveBeenCalledWith('old'); expect(el.textContent).toContain('历史原文') }
  else expect(old).not.toHaveBeenCalled()
})
