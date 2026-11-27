// @ references in the composer: the list of active projects, keyboard and
// mouse picks, and the project ids that go out with the message.
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../lib/api'
import { ui, wb } from '../lib/app'
import type { BotDelivery } from '../lib/bot-api'
import { DirectWorkspaceContext } from '../lib/direct-workspace'
import type { Mention, Message, Overview, Project, SupervisorBinding } from '../lib/types'
import ChatView from './ChatView'

;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

let root: Root
let el: HTMLDivElement
let sent: { text: string; mentions: Mention[]; delivery?: BotDelivery; ids?: string[] }[]

const project = (id: string, name: string, archived_at = 0) => ({ id, name, archived_at }) as Project

function setProjects(projects: Project[]) {
  wb.state.data = { projects, nodes: [], personas: [], tasks: [], runs: [], approvals: [], discovered: [] } as Overview
  wb.emit()
}

type BotView = NonNullable<React.ComponentProps<typeof ChatView>['bot']>

async function render(supervisor: SupervisorBinding = { state: 'unbound', module: 'none' }, bot?: BotView) {
  await act(async () =>
    root.render(
      <DirectWorkspaceContext.Provider value={{ supervisor }}><ChatView
        label="对话"
        threadId=""

        title="sous"
        avatar={null}

        onSend={async (text, ids, mentions, _files, delivery) => { sent.push({ text, mentions, ...(delivery ? { delivery } : {}), ...(ids.length ? { ids } : {}) }) }}
        placeholder="说点什么"
        empty={null}
        bot={bot}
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
  vi.spyOn(globalThis, 'fetch').mockRejectedValue(new Error('No workspace network in composer tests'))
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
  vi.restoreAllMocks()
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

describe('Bot chat composer and message location', () => {
  const botView = {
    header: null, recipient: null, mention: null, threadIds: [], messages: [], authoritative: true,
    content: () => null,
  }

  it('prefills a resend draft once and waits for explicit submission', async () => {
    const consume = vi.fn()
    const resendDraft = { text: '尚未确认送达的正文', consume }
    await render(undefined, { ...botView, resendDraft })
    expect(box().value).toBe(resendDraft.text)
    expect(consume).toHaveBeenCalledTimes(1)
    expect(sent).toHaveLength(0)
    await render(undefined, { ...botView, resendDraft })
    expect(box().value).toBe(resendDraft.text)
    expect(consume).toHaveBeenCalledTimes(1)
    await key('Enter')
    expect(sent).toEqual([{ text: resendDraft.text, mentions: [] }])
  })

  it('uses Bot candidates instead of legacy projects for a typed recipient', async () => {
    setProjects([project('legacy', '旧项目')])
    await render(undefined, { ...botView, recipients: { open: false, ambiguous: false, setOpen: vi.fn(), rows: [], mentions: [
      { id: 'lead-one', name: '新名字', projectName: '官网', projectId: 'website', hint: 'one.git' },
    ] } })
    act(() => box().focus())
    await type('@官')
    expect(options()).toHaveLength(1)
    expect(options()[0]).toContain('one.git')
    await key('Enter')
    expect(box().value).toBe('@新名字 ')
    await type('看一下')
    await key('Enter')
    expect(sent).toEqual([{ text: '@新名字 看一下', mentions: [{ project_id: 'website', name: '新名字' }] }])
  })

  const agentView = (delivery_modes: BotDelivery[], phase = 'prompting'): BotView => ({
    ...botView, agent: { id: 'agent', state: 'running', phase, delivery_modes },
  })
  const deliveryButtons = () => [...el.querySelectorAll<HTMLButtonElement>('.bc-delivery button')]
  const selectedMode = () => deliveryButtons().find((b) => b.getAttribute('aria-pressed') === 'true')?.textContent

  it.each([
    { modes: ['interrupt', 'queue'] as BotDelivery[], labels: ['排队', '打断'], defaultLabel: '排队' },
    { modes: ['interrupt', 'piggyback', 'queue'] as BotDelivery[], labels: ['排队', '捎带', '打断'], defaultLabel: '捎带' },
  ])('orders the advertised $labels and resets to $defaultLabel after sending', async ({ modes, labels, defaultLabel }) => {
    await render(undefined, agentView(modes))
    expect(deliveryButtons().map((b) => b.textContent)).toEqual(labels)
    expect(selectedMode()).toBe(defaultLabel)
    await act(async () => deliveryButtons().at(-1)!.click())
    expect(selectedMode()).toBe('打断')
    await type('继续')
    await key('Enter')
    expect(sent).toEqual([{ text: '继续', mentions: [], delivery: 'interrupt' }])
    expect(selectedMode()).toBe(defaultLabel)
  })

  it.each([
    { modes: ['queue'] as BotDelivery[], phase: 'prompting' },
    { modes: ['queue', 'interrupt'] as BotDelivery[], phase: 'waiting_quota' },
  ])('hides the switch for $phase with $modes when there is no running choice', async ({ modes, phase }) => {
    await render(undefined, agentView(modes, phase))
    expect(deliveryButtons()).toEqual([])
    await type('继续')
    await key('Enter')
    expect(sent).toEqual([{ text: '继续', mentions: [], delivery: 'queue' }])
  })

  it('keeps existing draft attachments but blocks agent uploads and sends until removed', async () => {
    const file = new File(['draft'], 'draft.txt', { type: 'text/plain' })
    const upload = vi.spyOn(api, 'upload').mockResolvedValue({ id: 'file', name: file.name, mime: file.type, size: file.size } as Awaited<ReturnType<typeof api.upload>>)
    const drop = async () => {
      const event = new Event('drop', { bubbles: true, cancelable: true })
      Object.defineProperty(event, 'dataTransfer', { value: { types: ['Files'], files: [file] } })
      await act(async () => box().dispatchEvent(event))
    }
    try {
      await render(undefined, botView)
      await drop()
      expect(upload).toHaveBeenCalledOnce()
      await type('保留草稿')
      await render(undefined, agentView(['queue', 'interrupt']))
      expect(el.querySelector<HTMLButtonElement>('.bc-attachment-locked button')?.disabled).toBe(true)
      expect(el.querySelector('.bc-attachment-locked')?.getAttribute('data-tip')).toBe('子 agent 暂不支持附件')
      expect(el.querySelector('.bc-attachment-note')?.textContent).toContain('请在发送前移除附件')
      await drop()
      await key('Enter')
      expect(upload).toHaveBeenCalledOnce()
      expect(sent).toEqual([])
      expect(box().value).toBe('保留草稿')
      await act(async () => el.querySelector<HTMLButtonElement>('button[aria-label="移除 draft.txt"]')!.click())
      await key('Enter')
      expect(sent).toEqual([{ text: '保留草稿', mentions: [], delivery: 'queue' }])
    } finally { upload.mockRestore() }
  })

  it('shows the floating unread count offscreen and follows the latest page on click', async () => {
    const messages: Message[] = [{ id: 'old', thread_id: 'chat', role: 'assistant', seq: 1, created_at: 1, content: '旧消息' }]
    const loadLatest = vi.fn().mockResolvedValue(undefined)
    const onLatestVisibility = vi.fn()
    const show = (unloadedLatest: boolean, unread: number) => render(undefined, { ...botView, messages, unloadedLatest, unread,
      content: () => <p>消息</p>, loadLatest, onLatestVisibility })
    await show(true, 0)
    const scroll = el.querySelector<HTMLElement>('.bc-timeline')!
    const end = el.querySelector<HTMLElement>('.bc-timeline-end')!
    const back = () => el.querySelector<HTMLButtonElement>('.bc-back-latest')
    const rect = (height: number) => ({ top: 0, bottom: height } as DOMRect)
    Object.defineProperty(scroll, 'clientHeight', { value: 200 })
    vi.spyOn(scroll, 'getBoundingClientRect').mockReturnValue(rect(200))
    const endRect = vi.spyOn(end, 'getBoundingClientRect').mockReturnValue(rect(320))
    const scrollTo = vi.spyOn(scroll, 'scrollTo').mockImplementation(() => {})
    expect(back()?.textContent).toBe('回到最新')
    await show(true, 2)
    expect(back()?.textContent).toBe('2 条新消息')
    await act(async () => back()?.click())
    expect(loadLatest).toHaveBeenCalledOnce()
    expect(scrollTo).toHaveBeenCalledWith(expect.objectContaining({ behavior: 'smooth' }))
    await show(false, 2)
    expect(onLatestVisibility).toHaveBeenLastCalledWith(false)
    endRect.mockReturnValue(rect(180))
    act(() => scroll.dispatchEvent(new Event('scroll')))
    expect(back()).toBeNull()
    expect(onLatestVisibility).toHaveBeenLastCalledWith(true)
  })

  it('waits for the phone pane push before focusing, scrolling and highlighting the target', async () => {
    el.className = 'bc-main'
    el.setAttribute('data-page', '')
    el.style.animationName = 'bc-push-in'
    el.style.transform = 'translateX(50%)'
    const row: Message = { id: 'target', thread_id: 'chat', role: 'assistant', seq: 1, created_at: 1, content: '目标' }
    const content: BotView['content'] = () => <div data-locate={row.id} className="bc-location-event" tabIndex={-1}>{row.content}</div>
    await render(undefined, { ...botView, messages: [row], content, locate: { id: row.id, nonce: 1, highlightEvent: true } })
    const target = el.querySelector<HTMLElement>('[data-locate=target]')!
    const scroll = vi.spyOn(el.querySelector<HTMLElement>('.bc-scroll')!, 'scrollTo')
    const end = () => Object.assign(new Event('animationend', { bubbles: true }), { animationName: 'bc-push-in' })
    act(() => target.dispatchEvent(end()))
    expect(scroll).not.toHaveBeenCalled()
    expect(document.activeElement).not.toBe(target)
    expect(target.classList.contains('bc-located')).toBe(false)
    el.style.transform = 'none'
    act(() => el.dispatchEvent(end()))
    expect(scroll).toHaveBeenCalledExactlyOnceWith({ top: expect.any(Number), behavior: 'smooth' })
    expect(document.activeElement).toBe(target)
    expect(target.classList.contains('bc-located')).toBe(true)
  })

  it('updates a parked receipt without replacing the focused row or initiating another scroll', async () => {
    const row: Message = { id: 'root', thread_id: 'chat', role: 'user', seq: 1, created_at: 1, content: '原消息' }
    const locate = { id: row.id, nonce: 1 }
    const show = (receipt: string) => render(undefined, { ...botView, messages: [row], unloadedLatest: true, locate,
      content: () => <div data-locate={row.id} tabIndex={-1}>{row.content}<span>{receipt}</span></div> })
    await show('已读')
    const target = el.querySelector<HTMLElement>('[data-locate=root]')!
    const scroll = el.querySelector<HTMLElement>('.bc-timeline')!
    const scrollTo = vi.spyOn(scroll, 'scrollTo')
    scroll.scrollTop = 134
    await show('已转给负责人')
    await show('负责人已回复')
    expect(el.querySelector('[data-locate=root]')).toBe(target)
    expect(document.activeElement).toBe(target)
    expect(target.textContent).toBe('原消息负责人已回复')
    expect(scrollTo).not.toHaveBeenCalled()
    expect(scroll.scrollTop).toBe(134)
  })

  it('replaces the previous message highlight and clears the latest after 1.2 s', async () => {
    vi.useFakeTimers()
    try {
      const messages = ['first', 'second'].map((id, i): Message => ({
        id, thread_id: 'chat', role: 'assistant', seq: i + 1, created_at: 1, content: id,
      }))
      const content: BotView['content'] = (item) =>
        item.kind === 'message' ? <div data-locate={item.message.id} tabIndex={-1}>{item.message.content}</div> : null
      const show = (id: string, nonce: number) => render(undefined, { ...botView, messages, content, locate: { id, nonce } })
      const highlighted = () => Array.from(el.querySelectorAll('.bc-located')).map((n) => n.textContent)
      await show('first', 1)
      expect(highlighted()).toEqual(['first'])
      await act(async () => vi.advanceTimersByTime(400))
      await show('second', 2)
      expect(highlighted()).toEqual(['second'])
      await act(async () => vi.advanceTimersByTime(1199))
      expect(highlighted()).toEqual(['second'])
      await act(async () => vi.advanceTimersByTime(1))
      expect(highlighted()).toEqual([])
    } finally { vi.useRealTimers() }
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
