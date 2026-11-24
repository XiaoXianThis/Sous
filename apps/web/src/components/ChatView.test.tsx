// @ references in the composer: the list of active projects, keyboard and
// mouse picks, and the project ids that go out with the message.
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { ui, wb } from '../lib/app'
import { DirectWorkspaceContext } from '../lib/direct-workspace'
import type { Mention, Overview, Project, SupervisorBinding } from '../lib/types'
import ChatView from './ChatView'

;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

let root: Root
let el: HTMLDivElement
let sent: { text: string; mentions: Mention[] }[]

const project = (id: string, name: string, archived_at = 0) => ({ id, name, archived_at }) as Project

function setProjects(projects: Project[]) {
  wb.state.data = { projects, nodes: [], personas: [], tasks: [], runs: [], approvals: [], discovered: [] } as Overview
  wb.emit()
}

async function render(supervisor: SupervisorBinding = { state: 'unbound', module: 'none' }) {
  await act(async () =>
    root.render(
      <DirectWorkspaceContext.Provider value={{ supervisor }}><ChatView
        label="对话"
        threadId=""
        threads={[]}
        title="sous"
        avatar={null}
        threadLabel={(t) => t.title}
        threadIcon={() => 'chat'}
        onPick={() => {}}
        onNew={() => {}}
        onSend={async (text, _ids, mentions) => { sent.push({ text, mentions }) }}
        placeholder="说点什么"
        empty={null}
      /></DirectWorkspaceContext.Provider>,
    ),
  )
}

const box = () => el.querySelector('textarea') as HTMLTextAreaElement
// The @ list is a Radix popover drawn in <body>, so these look in the whole document.
const options = () => Array.from(document.querySelectorAll('[role=option]')).map((o) => o.textContent)
const menu = () => document.querySelector('.mention-menu')

/** Types text at the caret like a user would: value, caret, then the input event. */
async function type(text: string) {
  const t = box()
  const at = t.selectionStart ?? t.value.length
  const value = t.value.slice(0, at) + text + t.value.slice(at)
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')!.set!.call(t, value)
    t.setSelectionRange(at + text.length, at + text.length)
    t.dispatchEvent(new Event('input', { bubbles: true }))
  })
}

async function key(k: string) {
  await act(async () => {
    box().dispatchEvent(new KeyboardEvent('keydown', { key: k, bubbles: true, cancelable: true }))
  })
}

beforeEach(() => {
  sent = []
  el = document.createElement('div')
  document.body.append(el)
  root = createRoot(el)
})
afterEach(() => {
  act(() => root.unmount())
  el.remove()
  wb.state.data = null
  ui.state.settings = ''
})

describe('@ references', () => {
  it('lists active projects only and filters as you type', async () => {
    setProjects([project('p1', 'sous'), project('p2', 'blog'), project('p3', 'old-site', 1)])
    await render()
    act(() => box().focus())
    await type('看看 @')
    expect(options()).toEqual(['sous', 'blog'])
    await type('bl')
    expect(options()).toEqual(['blog'])
  })

  it('picks with the keyboard and sends the project id', async () => {
    setProjects([project('p1', 'sous'), project('p2', 'blog')])
    await render()
    act(() => box().focus())
    await type('@')
    await key('ArrowDown')
    expect(document.querySelector('[aria-selected=true]')?.textContent).toBe('blog')
    await key('Enter')
    expect(box().value).toBe('@blog ')
    expect(box().selectionStart).toBe(6)
    expect(menu()).toBeNull()
    expect(el.querySelector('.mention-layer mark')?.textContent).toBe('@blog')
    await type('要发版')
    await key('Enter')
    expect(sent).toEqual([{ text: '@blog 要发版', mentions: [{ project_id: 'p2', name: 'blog' }] }])
  })

  it('picks with the mouse, keeping the text after the caret', async () => {
    setProjects([project('p1', 'sous'), project('p2', 'blog')])
    await render()
    act(() => box().focus())
    await type('改一下')
    box().setSelectionRange(0, 0)
    await type('@so')
    await act(async () => (document.querySelector('[role=option]') as HTMLButtonElement).click())
    expect(box().value).toBe('@sous 改一下')
    await key('Enter')
    expect(sent[0].mentions).toEqual([{ project_id: 'p1', name: 'sous' }])
  })

  it('Tab picks, Escape closes without picking', async () => {
    setProjects([project('p1', 'sous')])
    await render()
    act(() => box().focus())
    await type('@s')
    await key('Escape')
    expect(menu()).toBeNull()
    await type('x')
    expect(menu()).toBeNull()
    await type(' @')
    await key('Tab')
    expect(box().value).toBe('@sx @sous ')
  })

  it('drops a reference whose tag was deleted', async () => {
    setProjects([project('p1', 'sous')])
    await render()
    act(() => box().focus())
    await type('@')
    await key('Enter')
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')!.set!.call(box(), 'sous 好的')
      box().dispatchEvent(new Event('input', { bubbles: true }))
    })
    await key('Enter')
    expect(sent).toEqual([{ text: 'sous 好的', mentions: [] }])
  })

  it('says so when there is nothing to reference', async () => {
    setProjects([project('p3', 'old-site', 1)])
    await render()
    act(() => box().focus())
    await type('@')
    expect(options()).toEqual([])
    expect(menu()?.textContent).toContain('没有可引用的项目')
    await key('Enter')
    expect(sent).toEqual([{ text: '@', mentions: [] }])
  })
})

vi.mock('../lib/phone', () => ({ usePhone: () => phone.value }))
const phone = vi.hoisted(() => ({ value: false }))

describe('direct workspace composer', () => {
  it.each(['unbound', 'unconfigured'] as const)('keeps saving messages with supervisor state %s', async (state) => {
    await render({ state, module: state === 'unbound' ? 'none' : 'acp' })
    expect(el.querySelector('[role=status]')?.textContent).toContain('消息会保存')
    await type('先记下一条')
    await key('Enter')
    expect(sent).toEqual([{ text: '先记下一条', mentions: [] }])
  })

  it('links a missing model to Settings → 模型 even when no module is running', async () => {
    await render({ state: 'unconfigured', module: '', selection: 'acp', generation: 1, choices: ['none', 'acp'] })
    expect(el.querySelector('[role=status]')?.textContent).toContain('还没选模型。消息会保存')
    expect(el.textContent).not.toContain('主管')
    const link = [...el.querySelectorAll('button')].find(b => b.textContent === '选模型')!
    await act(async () => link.click())
    expect(ui.state.settings).toBe('model')
  })

  it('does not link an unmanaged workspace to unavailable settings', async () => {
    await render({ state: 'unconfigured', module: 'acp' })
    expect(el.textContent).toContain('还没选模型')
    expect([...el.querySelectorAll('button')].some(b => b.textContent === '选模型')).toBe(false)
  })

  it('dismisses the phone keyboard', async () => {
    phone.value = true
    try {
      await render()
      act(() => box().focus())
      expect(el.querySelector('[data-typing]')).not.toBeNull()
      const hide = el.querySelector('[aria-label=收起键盘]') as HTMLButtonElement
      expect(hide).not.toBeNull()
      act(() => hide.click())
      expect(document.activeElement).not.toBe(box())
      expect(el.querySelector('.kb-hide')).toBeNull()
    } finally { phone.value = false }
  })
})
