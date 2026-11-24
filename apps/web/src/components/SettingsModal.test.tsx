// Settings on a phone: a grouped list that pushes each page in, with a back
// button the edge swipe can press, and Escape going back before closing.
import { act, useState } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { ui } from '../lib/app'
import { DirectWorkspaceContext, SupervisorBindingContext } from '../lib/direct-workspace'
import type { SupervisorBinding, SupervisorModelView, WorkspaceCapabilities } from '../lib/types'

let phone = true
vi.mock('../lib/phone', () => ({ PHONE_QUERY: '(max-width: 760px)', usePhone: () => phone }))
const auth = vi.hoisted(() => ({ desktopPage: vi.fn(), unlockDesktop: vi.fn(), workspacePasskey: vi.fn() }))
vi.mock('../lib/desktop-workspace', async importActual => ({ ...await importActual<typeof import('../lib/desktop-workspace')>(), ...auth }))
vi.mock('../lib/workspace-passkey', () => ({ workspacePasskey: auth.workspacePasskey }))

const { default: SettingsModal } = await import('./SettingsModal')

;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

let root: Root
let el: HTMLDivElement

function SettingsWorkspace({ initial }: { initial: WorkspaceCapabilities }) {
  const [supervisor, update] = useState(initial.supervisor)
  return <DirectWorkspaceContext.Provider value={{ ...initial, supervisor }}>
    <SupervisorBindingContext.Provider value={update}><SettingsModal onLogout={() => {}} /></SupervisorBindingContext.Provider>
  </DirectWorkspaceContext.Provider>
}

async function render(capabilities: WorkspaceCapabilities = { supervisor: { state: 'unbound', module: 'none' } }) {
  await act(async () => root.render(<SettingsWorkspace initial={capabilities} />))
}
async function set(settings: string) {
  await act(async () => {
    ui.state.settings = settings
    ui.emit()
  })
}
const click = (b: Element) => act(async () => (b as HTMLElement).click())
const managed = { state: 'unconfigured', module: '', generation: 1, selection: 'acp', choices: ['none', 'acp'] } satisfies SupervisorBinding
const noModel: SupervisorModelView = { configured: false, key_set: false }
const managedReady: SupervisorBinding = { ...managed, state: 'configured', module: 'acp', generation: 2 }
const savedModel: SupervisorModelView = {
  configured: true, key_set: true, kind: 'openai-chat', base_url: 'http://127.0.0.1:11434/v1', model: 'saved-model',
}
const modelPath = '/api/v1/supervisor/model'
const form = () => el.querySelector<HTMLFormElement>('form[aria-label="主管模型"]')!
const field = (text: string) => [...form().querySelectorAll('label')].find(l => l.firstChild?.textContent === text)!.control as HTMLInputElement | HTMLSelectElement
const submit = () => act(async () => { form().dispatchEvent(new Event('submit', { bubbles: true, cancelable: true })) })
const payload = (req?: RequestInit) => JSON.parse(new TextDecoder().decode(req?.body as Uint8Array))
const problem = (status: number, code: string) => Response.json({ error: { code } }, { status })

const input = async (text: string, value: string) => act(async () => {
  const e = field(text)
  const select = e instanceof HTMLSelectElement
  Object.getOwnPropertyDescriptor(select ? HTMLSelectElement.prototype : HTMLInputElement.prototype, 'value')!.set!.call(e, value)
  e.dispatchEvent(new Event(select ? 'change' : 'input', { bubbles: true }))
})

function hub(handler: (req?: RequestInit, path?: string) => Response) {
  const fetch = vi.fn(async (url: URL, req?: RequestInit) => {
    expect(url.origin).toBe(location.origin)
    return handler(req, url.pathname)
  })
  vi.stubGlobal('fetch', fetch)
  return fetch
}
// Radix listens on the document, where a key press (or the phone's edge swipe, lib/ios.ts) arrives.
const press = (key: string) => act(async () => { document.body.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true })) })

beforeEach(() => {
  // Do not make live requests from settings pages.
  vi.stubGlobal('fetch', vi.fn(() => new Promise(() => {})))
  auth.desktopPage.mockReset()
  auth.unlockDesktop.mockReset()
  auth.workspacePasskey.mockReset()
  phone = true
  el = document.createElement('div')
  document.body.append(el)
  root = createRoot(el)
})
afterEach(async () => {
  await act(async () => root.unmount())
  el.remove()
  ui.state.settings = ''
  vi.unstubAllGlobals()
})

describe('SettingsModal on a phone', () => {
  it('lists the pages in groups and pushes one in', async () => {
    await set('home')
    await render()
    const rows = [...el.querySelectorAll('.ios-row')].map((r) => r.textContent)
    expect(rows).toEqual(['模型', '项目', '账号与设备', '通用'])
    expect(el.querySelectorAll('.ios-group').length).toBe(2)
    expect(el.querySelector('[data-back]')).toBeNull()

    await click([...el.querySelectorAll('.ios-row')].find((r) => r.textContent === '通用')!)
    expect(ui.state.settings).toBe('general')
    const page = el.querySelector('[data-page]')
    expect(page?.classList.contains('push-in')).toBe(true)
    expect(page?.querySelector('h1')?.textContent).toBe('通用')
    expect(el.querySelector('[role="radiogroup"]')).not.toBeNull()

    await click(el.querySelector('[data-back]')!)
    expect(ui.state.settings).toBe('home')
  })

  it('only offers ACP and no supervisor on a managed desktop', async () => {
    await set('supervisor')
    await render({ supervisor: { state: 'unbound', module: 'none', generation: 1, selection: 'none', choices: ['none', 'acp'] } })
    expect(el.querySelectorAll('input[name=local-supervisor]')).toHaveLength(2)
    expect(el.textContent).toContain('Sous ACP 主管')
    expect(el.textContent).toContain('不使用主管')
  })

  it('does not expose desktop model settings or load the profile on other Hubs', async () => {
    const fetch = hub(() => Response.json({}))
    await set('supervisor')
    await render({ hosted_workspace: true, supervisor: { state: 'unbound', module: 'none' } })
    expect(el.querySelector('[aria-label="本机主管绑定"]')).toBeNull()
    expect(fetch).not.toHaveBeenCalled()
  })

  it.each([true, false])('requires an explicit model address and reauthenticates writes (desktop page: %s)', async desktop => {
    auth.desktopPage.mockReturnValue(desktop)
    const save = vi.fn()
    const fetch = hub((req, path) => {
      expect(path).toBe(modelPath)
      if (req?.method === 'GET') return Response.json(noModel)
      const body = payload(req)
      save(body)
      if (save.mock.calls.length === 1) return problem(401, 'reauth')
      return Response.json({ model: { ...savedModel, model: body.model }, supervisor: managedReady })
    })
    await set('supervisor')
    await render({ supervisor: managed })
    expect(fetch).toHaveBeenCalledTimes(1)
    expect(el.textContent).toContain('当前：Sous ACP 主管 · 尚未配置模型')
    expect(form().textContent).not.toContain('连接方式')
    expect(field('接口类型').value).toBe('openai-chat')
    expect(field('Base URL').value).toBe('')
    expect(field('模型 ID').value).toBe('')
    expect(form().querySelector('button[type=submit]')?.textContent).toBe('保存并测试')

    await input('Base URL', savedModel.base_url!)
    await input('模型 ID', 'installed-model')
    await input('API 密钥', 'test-key')
    expect((field('API 密钥') as HTMLInputElement).type).toBe('password')
    await submit()
    expect(auth.unlockDesktop).toHaveBeenCalledTimes(desktop ? 1 : 0)
    expect(auth.workspacePasskey).toHaveBeenCalledTimes(desktop ? 0 : 1)
    expect(save).toHaveBeenCalledTimes(2)
    for (const [body] of save.mock.calls) expect(body).toEqual({
      generation: 1, kind: 'openai-chat', model: 'installed-model', base_url: savedModel.base_url, api_key: 'test-key',
    })
    expect(field('模型 ID').value).toBe('installed-model')
    expect(field('API 密钥').value).toBe('')
    expect(form().textContent).toContain('密钥已保存')
    expect(el.textContent).toContain('连接测试通过，已保存并应用主管模型')
    expect(el.textContent).not.toContain('尚未配置模型')
  })

  it('accepts a user-supplied HTTPS endpoint without changing workspace mode', async () => {
    const save = vi.fn()
    hub((req, path) => {
      expect(path).toBe(modelPath)
      if (req?.method === 'GET') return Response.json(noModel)
      save(payload(req))
      return problem(409, 'binding_unavailable')
    })
    await set('supervisor')
    await render({ supervisor: managed })
    expect(form().textContent).toContain('不经过 Sous 云端')
    expect(form().textContent).toContain('工作区信息可能发送给该服务')
    await input('API 密钥', 'discard-on-switch')
    await input('Base URL', 'https://models.example.test/v1')
    expect(field('API 密钥').value).toBe('')
    await input('接口类型', 'anthropic-messages')
    await input('模型 ID', 'remote-model')
    expect(save).not.toHaveBeenCalled()
    await submit()
    expect(save).toHaveBeenCalledExactlyOnceWith({ generation: 1, kind: 'anthropic-messages', model: 'remote-model', base_url: 'https://models.example.test/v1' })
    expect(el.querySelector('[role=alert]')?.textContent).toContain('Sous ACP 未通过连接测试')
    expect(el.textContent).toContain('尚未配置模型')
    expect(field('模型 ID').value).toBe('remote-model')
  })

  it('leaves an existing key untouched unless the user explicitly clears it', async () => {
    const save = vi.fn()
    hub((req, path) => {
      expect(path).toBe(modelPath)
      if (req?.method === 'GET') return Response.json(savedModel)
      const body = payload(req)
      save(body)
      return Response.json({ model: { ...savedModel, key_set: body.api_key !== '' }, supervisor: { ...managedReady, generation: body.generation + 1 } })
    })
    await set('supervisor')
    await render({ supervisor: managedReady })
    expect(field('API 密钥').value).toBe('')
    expect(form().textContent).toContain('留空保留现有密钥')
    await submit()
    expect(save.mock.calls[0][0]).not.toHaveProperty('api_key')
    await click(form().querySelector('input[type=checkbox]')!)
    await submit()
    expect(save.mock.calls[1][0]).toMatchObject({ generation: 3, api_key: '' })
    expect(form().querySelector('input[type=checkbox]')).toBeNull()
  })

  it('refreshes the binding and profile after a generation conflict', async () => {
    let stale = false
    hub((req, path) => {
      if (path === '/api/v1/capabilities') return Response.json({ supervisor: managedReady })
      expect(path).toBe(modelPath)
      if (req?.method === 'GET') return Response.json(stale ? savedModel : noModel)
      stale = true
      return problem(409, 'binding_stale')
    })
    await set('supervisor')
    await render({ supervisor: managed })
    await input('模型 ID', 'old-draft')
    await input('API 密钥', 'secret-draft')
    await submit()
    expect(el.querySelector('[role=alert]')?.textContent).toContain('主管设置已在别处更改')
    expect(field('模型 ID').value).toBe('saved-model')
    expect(field('API 密钥').value).toBe('')
  })

  it('goes back to the list on Escape, then closes', async () => {
    await set('appearance')
    await render()
    await press('Escape')
    expect(ui.state.settings).toBe('home')
    await press('Escape')
    expect(ui.state.settings).toBe('')
  })

  it('opens the first page for "home" on a desktop', async () => {
    phone = false
    await set('home')
    await render()
    // A modal dialog drawn in <body>.
    const d = document.querySelector('[role=dialog][aria-label=设置]')!
    expect(d.getAttribute('aria-modal')).toBe('true')
    expect(document.querySelector('.ios-row')).toBeNull()
    expect(d.querySelector('[aria-current="page"]')?.textContent).toBe('模型')
  })

  it('stays in place under the tab bar on a phone, not modal', async () => {
    await set('home')
    await render()
    const d = el.querySelector('[role=dialog][aria-label=设置]')!
    expect(d).not.toBeNull()
    expect(d.hasAttribute('aria-modal')).toBe(false)
  })
})
