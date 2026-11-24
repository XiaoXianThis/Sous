// Topics and plans in the UI (decision 0034): the plan card's 通过, the
// grouped topic list and adding / restoring signals in the inbox.
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { chat } from '../lib/app'
import type { Message } from '../lib/types'
import type { ProjectTopic, Signal } from '../lib/topics-plans'

const calls: { name: string; args: unknown[] }[] = []
let signals: Signal[] = []
let planStatus = 'pending'
vi.mock('../lib/topics-plans', async (orig) => {
  const real = await orig<typeof import('../lib/topics-plans')>()
  const record = (name: string, result: (...a: unknown[]) => unknown) => (...args: unknown[]) => { calls.push({ name, args }); return Promise.resolve(result(...args)) }
  const view = () => ({ plan: { id: 'P1', status: planStatus, title: '登录改造', version: 1, body: { tasks: [], acceptance: [] } }, versions: [], comments: [], tasks: [] })
  return {
    ...real,
    topicsApi: {
      plan: record('plan', view),
      approve: record('approve', () => { planStatus = 'executing'; return view() }),
      signals: record('signals', (_p, status) => ({ signals: signals.filter((s) => !status || s.status === status) })),
      addSignal: record('addSignal', () => ({ signal: {}, duplicate: false })),
      restore: record('restore', (id) => { signals = signals.map((s) => (s.id === id ? { ...s, status: 'pending' } : s)); return { signal: {} } }),
    },
  }
})

const { PlanReviewCard } = await import('./TopicCards')
const { TopicList, InboxPane } = await import('./ProjectTopics')

;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true
let root: Root
let el: HTMLDivElement
const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)) })
const button = (text: string) => [...el.querySelectorAll('button')].find((b) => b.textContent?.trim().startsWith(text))!

beforeEach(() => {
  calls.length = 0
  el = document.createElement('div')
  document.body.append(el)
  root = createRoot(el)
})
afterEach(async () => {
  await act(async () => root.unmount())
  el.remove()
  chat.state.threads = []
})

describe('plan card', () => {
  it('approves from the main chat with one click', async () => {
    planStatus = 'pending'
    chat.state.threads = [{ id: 'main', title: '主线', kind: 'main', created_at: 0, updated_at: 0, archived: false } as never]
    const m: Message = { id: 'm', thread_id: 'main', role: 'assistant', kind: 'plan_review', content: '方案待确认：《登录改造》v1', seq: 3, created_at: 0, source: { plan_id: 'P1', project_id: 'proj', run_id: '', agent: '' } }
    await act(async () => root.render(<PlanReviewCard message={m} time="10:00" />))
    await flush()
    await act(async () => button('通过').click())
    await flush()
    expect(calls.find((c) => c.name === 'approve')?.args).toEqual(['P1', 'main_chat'])
    expect(el.textContent).toContain('执行中')
    expect([...el.querySelectorAll('button')].some((b) => b.textContent === '通过')).toBe(false)
  })
})

describe('topic list', () => {
  it('groups topics: needs you, discussing, executing, ended', async () => {
    const t = (id: string, group: ProjectTopic['group'], extra: Partial<ProjectTopic> = {}): ProjectTopic => ({
      id, project_id: 'p', thread_id: 't', title: id, status: group === 'ended' ? 'closed' : 'open', stage: 'discussing', heat: 2,
      board: { conclusion: '', open_questions: [], rejected: [] }, created_at: 1, updated_at: 1, group, signals: 2, plans: [], tasks: [], ...extra,
    })
    const topics = [t('支持 IE', 'ended', { close_reason: 'rejected' }), t('登录太慢', 'discussing'), t('修复支付回调', 'executing'),
      t('登录改造', 'needs_you', { plans: [{ id: 'P', title: '登录改造', version: 1, status: 'pending' }] })]
    await act(async () => root.render(<TopicList topics={topics} selected="" onTopic={() => {}} />))
    const groups = [...el.querySelectorAll('[data-group]')].map((g) => g.getAttribute('data-group'))
    expect(groups).toEqual(['needs_you', 'discussing', 'executing', 'ended'])
    expect(el.textContent).toContain('方案待确认：登录改造')
    expect(el.textContent).toContain('未通过')
  })
})

describe('inbox', () => {
  it('adds pasted feedback as several signals and restores an ignored one', async () => {
    signals = [{ id: 'S1', project_id: 'proj', source: 'manual', content: '加我微信', attachments: [], urgent: false, status: 'ignored', reason: '广告', received_seq: 1, created_at: Date.now(), triaged_at: Date.now(), updated_at: Date.now() }]
    await act(async () => root.render(<InboxPane project="proj" rev={0} onTopic={() => {}} />))
    await flush()
    const area = el.querySelector('textarea')!
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')!.set!.call(area, '登录太慢\n\n导出 PDF')
      area.dispatchEvent(new Event('input', { bubbles: true }))
    })
    await act(async () => button('收进收件箱').click())
    await flush()
    expect(calls.filter((c) => c.name === 'addSignal').map((c) => c.args[1])).toEqual(['登录太慢', '导出 PDF'])
    await act(async () => button('已忽略').click())
    await flush()
    expect(el.textContent).toContain('加我微信')
    await act(async () => button('恢复').click())
    await flush()
    expect(calls.find((c) => c.name === 'restore')?.args).toEqual(['S1'])
    expect(el.textContent).not.toContain('加我微信')
  })
})
