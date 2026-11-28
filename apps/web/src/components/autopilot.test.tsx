// The desktop autopilot UI (work/specs/autopilot-desktop): the first-run
// model choice, task cards, ask cards, folded long replies, the unread badge
// and settings opening on 模型.
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { chat, seen, ui } from '../lib/app'
import { DirectWorkspaceContext, SupervisorBindingContext } from '../lib/direct-workspace'
import { putHelper, resetHelpers, type HelperTask } from '../lib/helper-tasks'
import { setPrefs } from '../lib/prefs'
import type { Message, SupervisorBinding } from '../lib/types'
import MessageView from './Message'
import { settingsPath } from './SettingsModal'
import TaskCard from './TaskCard'
import Welcome from './Welcome'

let phone = false
vi.mock('../lib/phone', () => ({ PHONE_QUERY: '(max-width: 760px)', usePhone: () => phone }))

;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

let root: Root
let el: HTMLDivElement
const click = (b: Element) => act(async () => (b as HTMLElement).click())
const button = (text: string) => [...el.querySelectorAll('button')].find((b) => b.textContent?.includes(text))!
const body = (req?: RequestInit) => JSON.parse(new TextDecoder().decode(req?.body as Uint8Array))
const wait = (ms: number) => act(async () => { await new Promise((r) => setTimeout(r, ms)) })
type Handler = (path: string, req?: RequestInit) => Response
function hub(handler: Handler) {
  const fetch = vi.fn(async (url: URL, req?: RequestInit) => handler(url.pathname + url.search, req))
  vi.stubGlobal('fetch', fetch)
  return fetch
}
async function setValue(e: HTMLInputElement | HTMLSelectElement, value: string) {
  await act(async () => {
    const select = e instanceof HTMLSelectElement
    Object.getOwnPropertyDescriptor(select ? HTMLSelectElement.prototype : HTMLInputElement.prototype, 'value')!.set!.call(e, value)
    e.dispatchEvent(new Event(select ? 'change' : 'input', { bubbles: true }))
  })
}
const labelled = (text: string) => [...el.querySelectorAll('label')].find((l) => l.firstChild?.textContent === text)!.control as HTMLInputElement | HTMLSelectElement

beforeEach(() => {
  vi.stubGlobal('fetch', vi.fn(() => new Promise(() => {})))
  setPrefs({ verbosity: 'brief', notify: 'all', advanced: false })
  el = document.createElement('div')
  document.body.append(el)
  root = createRoot(el)
})
afterEach(async () => {
  await act(async () => root.unmount())
  el.remove()
  resetHelpers()
  chat.state.messages = {}
  chat.state.threads = []
  ui.state.settings = ''
  delete window.sousDesktop
  vi.unstubAllGlobals()
})

describe('first-run welcome', () => {
  const binding = { state: 'unconfigured', module: '', generation: 1, selection: 'lead', choices: ['none', 'lead'] } satisfies SupervisorBinding
  const preset = {
    id: 'deepseek', name: 'DeepSeek', protocol: 'openai-chat', base_url: 'https://api.deepseek.com/v1', key_url: 'https://keys.example',
    needs_key: true, local: false, recommended: ['deepseek-chat'], efforts: ['low', 'high'],
  }
  it('picks a provider, lists its models after the key and saves, explaining a bad key', async () => {
    const saves: unknown[] = []
    const lists: unknown[] = []
    hub((path, req) => {
      // The Hub also lists a 自定义 entry; the grid shows its own card once.
      if (path === '/api/v1/models/presets') return Response.json({ presets: [preset, { id: 'custom', name: '自定义', protocol: 'openai-chat', base_url: '', needs_key: false }] })
      if (path === '/api/v1/models/local') return Response.json({ error: { code: 'not_found' } }, { status: 404 })
      if (path === '/api/v1/models/list') { lists.push(body(req)); return Response.json({ models: ['deepseek-reasoner', 'deepseek-chat'] }) }
      if (path === '/api/v1/supervisor/model') {
        saves.push(body(req))
        if (saves.length === 1) return Response.json({ error: { code: 'auth', message: 'bad key' } }, { status: 400 })
        return Response.json({ model: { configured: true, key_set: true }, supervisor: { ...binding, state: 'configured', generation: 2 } })
      }
      throw new Error(path)
    })
    const update = vi.fn()
    const done = vi.fn()
    await act(async () => root.render(
      <DirectWorkspaceContext.Provider value={{ supervisor: binding }}>
        <SupervisorBindingContext.Provider value={update}><Welcome onDone={done} onSkip={() => {}} /></SupervisorBindingContext.Provider>
      </DirectWorkspaceContext.Provider>,
    ))
    await wait(0)
    const cards = [...el.querySelectorAll('[aria-label="模型服务"] button')].map((b) => b.querySelector('span')?.textContent)
    expect(cards).toEqual(['DeepSeek', '本机模型', '自定义', 'Sous 云'])
    await click(button('DeepSeek'))
    expect(button('开始').disabled).toBe(true)
    await setValue(labelled('密钥') as HTMLInputElement, 'sk-1')
    await wait(500)
    expect(lists).toEqual([{ protocol: 'openai-chat', base_url: preset.base_url, api_key: 'sk-1', preset: 'deepseek' }])
    const model = labelled('模型') as HTMLSelectElement
    expect([...model.options].map((o) => o.textContent)).toEqual(['deepseek-chat（推荐）', 'deepseek-reasoner'])
    expect(model.value).toBe('deepseek-chat')
    const effort = labelled('推理强度') as HTMLSelectElement
    expect([...effort.options].map((o) => o.textContent)).toEqual(['默认', '低', '高'])
    await setValue(effort, 'high')
    await click(button('开始'))
    expect(saves[0]).toEqual({ generation: 1, kind: 'openai-chat', model: 'deepseek-chat', base_url: preset.base_url, effort: 'high', api_key: 'sk-1' })
    const alert = el.querySelector('[role=alert]')!
    expect(alert.textContent).toContain('密钥无效')
    expect(alert.querySelector('a')?.getAttribute('href')).toBe('https://keys.example')
    expect(done).not.toHaveBeenCalled()
    await click(button('开始'))
    expect(done).toHaveBeenCalledOnce()
    expect(update).toHaveBeenCalledWith(expect.objectContaining({ state: 'configured' }))
  })
})

describe('task cards', () => {
  const task = (extra: Partial<HelperTask> = {}): HelperTask => ({
    id: 't1', project_id: 'p1', thread_id: 'th', topic_id: '', kind: 'dev', title: '修复登录测试', state: 'running', changes: 0,
    verify_exit: -1, helper: 'codex', created_at: Date.now() - 12 * 60000, updated_at: Date.now(), ...extra,
  })
  const pill = () => el.querySelector('[data-testid=task-state]')?.textContent
  const buttons = () => [...el.querySelectorAll('[data-testid=task-card] .btn')].map((b) => b.textContent)
  it.each([
    ['awaiting_confirm', 0, '待你确认', ['确认开始', '停止']],
    ['running', 0, '进行中', ['停止']],
    ['done', 2, '已完成', ['合并到项目', '丢弃']],
    ['failed', 0, '失败', []],
    ['merged', 2, '已合并', ['撤销应用']],
  ] as const)('shows %s as %s with its buttons', async (state, changes, text, actions) => {
    putHelper(task({ state, changes }))
    await act(async () => root.render(<TaskCard id="t1" />))
    expect(pill()).toBe(text)
    expect(buttons()).toEqual(actions)
    expect(el.textContent).toContain('修复登录测试')
  })
  it('uses the P3 preview rather than the legacy card write', async () => {
    const approval = { approval_version: 'e'.repeat(64), candidate_rev: 1, manifest_digest: 'a'.repeat(64) }
    const preview = task({ state: 'done', changes: 2, merge: { state: 'blocked', candidate_rev: 1, approval } })
    const writes: unknown[] = []
    hub((path, req) => {
      if (path === '/api/v1/auto-tasks/t1' && req?.method === 'GET') return Response.json(preview)
      if (path === '/api/v1/tasks/t1/auto-work') return Response.json({ work: null })
      expect(path).toBe('/api/v1/auto-tasks/t1/merge')
      expect(req?.method).toBe('POST')
      writes.push(body(req))
      return Response.json({ approval_id: 'receipt', seq: 1 }, { status: 202 })
    })
    putHelper(preview)
    await act(async () => root.render(<TaskCard id="t1" />))
    expect(button('合并到项目')).toBeUndefined()
    await click(button('查看成果'))
    expect(writes).toEqual([])
    const confirm = [...document.querySelectorAll('.bc-foot button')].find(b => b.textContent === '合并')!
    await click(confirm)
    expect(writes).toEqual([approval])
  })
  it('merges, explains a conflict, and updates in place', async () => {
    let calls = 0
    hub((path, req) => {
      expect(path).toBe('/api/v1/auto-tasks/t1/merge')
      expect(req?.method).toBe('POST')
      calls++
      if (calls === 1) return Response.json({ error: { code: 'conflict', message: 'x' } }, { status: 409 })
      return Response.json({ task: task({ state: 'merged', changes: 2 }) })
    })
    putHelper(task({ state: 'done', changes: 2 }))
    await act(async () => root.render(<TaskCard id="t1" />))
    await click(button('合并到项目'))
    expect(el.querySelector('[role=alert]')?.textContent).toContain('冲突')
    expect(pill()).toBe('已完成')
    await click(button('合并到项目'))
    expect(pill()).toBe('已合并')
    expect(buttons()).toEqual(['撤销应用'])
  })
})

describe('messages', () => {
  it('answers an ask card with the option, pointing at the question', async () => {
    const sent: unknown[] = []
    hub((path, req) => {
      expect(path).toBe('/api/v1/threads/th/messages')
      sent.push(body(req))
      return Response.json({ message_id: 'u1', seq: 2, topic_id: '' })
    })
    const ask = { id: 'a1', thread_id: 'th', seq: 1, role: 'assistant', kind: 'ask', content: '先修哪个？', options: ['登录', '支付'], created_at: 0 } as Message
    chat.state.threads = [{ id: 'th', kind: 'main', title: '', created_at: 0, updated_at: 0, archived: false }] as never
    chat.state.messages.th = [ask]
    await act(async () => root.render(<MessageView message={ask} />))
    expect([...el.querySelectorAll('[data-testid=message-ask] button')].map((b) => b.textContent)).toEqual(['登录', '支付', '我来说'])
    await click(button('支付'))
    expect(sent).toEqual([{ content: '支付', context: { reply_to: 'a1' } }])
    expect(button('支付').getAttribute('aria-pressed')).toBe('true')
    expect(button('登录').disabled).toBe(true)
  })
  it('folds a reply longer than six lines to its first paragraph', async () => {
    const content = '都改好了，测试通过。\n\n细节一\n细节二\n细节三\n细节四\n细节五\n细节六'
    await act(async () => root.render(<MessageView message={{ id: 'r', thread_id: 'th', seq: 1, role: 'assistant', content, created_at: 0 } as Message} />))
    expect(el.textContent).toContain('都改好了')
    expect(el.textContent).not.toContain('细节六')
    await click(button('展开'))
    expect(el.textContent).toContain('细节六')
  })
  it('hides thinking and tool calls at 简洁', async () => {
    const m = { id: 'r', thread_id: 'th', seq: 1, role: 'assistant', content: '好了', thinking: '想想', tools: [{ name: 'task_list' }], created_at: 0 } as Message
    await act(async () => root.render(<MessageView message={m} />))
    expect(el.querySelector('[data-testid=supervisor-tools]')).toBeNull()
    expect(el.textContent).not.toContain('思考')
  })
})

describe('unread badge', () => {
  it('counts unread replies in the conversation list and tells the desktop', async () => {
    phone = true
    const setBadge = vi.fn()
    window.sousDesktop = { setBadge }
    const { default: Shell } = await import('./Shell')
    chat.state.threads = [{ id: 'th', kind: 'main', title: '', created_at: 0, updated_at: 0, archived: false }] as never
    chat.state.messages.th = [
      { id: 'u', thread_id: 'th', seq: 1, role: 'user', content: '在吗', created_at: 0 },
      { id: 'a', thread_id: 'th', seq: 2, role: 'assistant', content: '在', created_at: 0 },
      { id: 'n', thread_id: 'th', seq: 3, role: 'assistant', kind: 'notice', content: '好了', created_at: 0 },
      { id: 's', thread_id: 'th', seq: 4, role: 'assistant', kind: 'silent', content: '', created_at: 0 },
    ] as Message[]
    seen.state.bySeq = {}
    ui.state.current = 'th'
    ui.state.tab = 'work'
    try {
      await act(async () => root.render(<Shell onLogout={() => {}} />))
      const row = el.querySelector('.bc-row')!
      expect(row.querySelector('.bc-unread')?.textContent).toBe('2')
      expect(setBadge).toHaveBeenLastCalledWith(2)
      await click(row)
      expect(el.querySelector('.bc-unread')).toBeNull()
      expect(setBadge).toHaveBeenLastCalledWith(0)
    } finally {
      phone = false
      ui.state.tab = 'chat'
      ui.state.current = ''
    }
  })
})

describe('settings', () => {
  it('opens 模型 by default and keeps old page names working', () => {
    expect(settingsPath('model').tab).toBe('model')
    expect(settingsPath('supervisor')).toEqual({ tab: 'general', sub: 'advanced', adv: 'connection' })
    expect(settingsPath('machines')).toEqual({ tab: 'general', sub: 'advanced', adv: 'machines' })
    expect(settingsPath('usage')).toEqual({ tab: 'model', sub: 'usage', adv: '' })
  })
})
