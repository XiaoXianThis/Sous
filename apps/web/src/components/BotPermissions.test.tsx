import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { startSession, stopSession } from '../lib/app'
import type { Bot, BotPermissions } from '../lib/bot-api'
import { botSession } from '../lib/bot-session'
import { ProfileDialog } from './BotDialogs'

const verify = vi.hoisted(() => vi.fn())
vi.mock('../lib/workspace-passkey', () => ({ workspacePasskey: verify }))
;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

const bot: Bot = { id: 'lead', kind: 'lead', project_id: 'site', name: '官网', avatar: { kind: 'initial', value: '官' }, persona: '', profile_version: 1, perm_version: 7 }
const values = { project_ids: ['site'], max_parallel: 4, helpers: [], pool_ids: [], tools: [], network: 'off' as const }
const permissions = (version = 7, requested = false, effective = requested, unsupported: string[] = []): BotPermissions => ({
  version, unsupported, requested: { ...values, auto_merge: requested }, effective: { ...values, auto_merge: effective },
})
const snap = (body: object) => Response.json({ ...body, last_seq: 1 })
const response = (value: BotPermissions) => snap({ permissions: value })
const problem = (status: number, code: string, message: string) => Response.json({ error: { code, message } }, { status })

let el: HTMLElement
let root: Root
let socket: FixtureSocket
let snapshot: BotPermissions
const reads = vi.fn()
const patch = vi.fn<(body: unknown) => Response>()
class FixtureSocket {
  onmessage?: (event: { data: string }) => void
  constructor() { socket = this }
  close() {}
}

const toggle = () => document.querySelector<HTMLInputElement>('[role="switch"]')
const save = () => document.querySelector<HTMLButtonElement>('.bc-foot button')
const note = () => document.querySelector('.bc-foot [role="status"]')?.textContent
const dialog = () => document.querySelector('[role="dialog"]')!

async function open() {
  await act(async () => { await startSession(() => {}) })
  await act(async () => root.render(<ProfileDialog bot={bot} initial="perms" onClose={vi.fn()} onPlan={vi.fn()} />))
}
async function click(button: HTMLInputElement | HTMLButtonElement | null) {
  expect(button).not.toBeNull()
  await act(async () => button!.click())
}
async function changed() {
  await act(async () => socket.onmessage?.({ data: JSON.stringify({
    id: 'permission-change', type: 'bot.changed', seq: 2, ts: 1, actor: 'user', payload: { bot_id: bot.id, reason: 'permissions', perm_version: snapshot.version },
  }) }))
}

beforeEach(() => {
  el = document.createElement('div'); document.body.append(el)
  root = createRoot(el)
  snapshot = permissions()
  reads.mockReset(); patch.mockReset(); verify.mockReset().mockResolvedValue(undefined)
  vi.stubGlobal('WebSocket', FixtureSocket)
  vi.spyOn(globalThis, 'fetch').mockImplementation(async (url, options) => {
    switch (new URL(String(url), location.origin).pathname) {
      case '/api/v1/conversations': return snap({ conversations: [] })
      case '/api/v1/bots': return snap({ bots: [bot] })
      case '/api/v1/bots/lead': return snap({ bot: { ...bot, perm_version: snapshot.version } })
      case '/api/v1/todos': return snap({ todos: [], counts: {} })
      case '/api/v1/bots/lead/permissions':
        if (options?.method === 'PATCH') return patch(JSON.parse(new TextDecoder().decode(options.body as Uint8Array)))
        reads(); return response(snapshot)
      default: throw new Error(`Unexpected fixture path ${url}`)
    }
  })
})
afterEach(() => {
  act(() => { root.unmount(); stopSession() }); el.remove()
  vi.unstubAllGlobals(); vi.restoreAllMocks()
})

describe('Bot auto-merge permissions', () => {
  it('renders the requested value as read-only text when auto_merge is unsupported', async () => {
    snapshot = permissions(7, true, false, ['auto_merge'])
    await open()
    const label = [...dialog().querySelectorAll('dt')].find((field) => field.textContent === '自动合并')
    expect(label?.nextElementSibling?.textContent).toBe('开')
    expect(toggle()).toBeNull()
    expect(save()).toBeNull()
    expect(dialog().textContent).toContain('当前权限只读')
  })

  it('keeps requested on and explains when effective policy is off', async () => {
    snapshot = permissions(7, true, false)
    await open()
    expect(toggle()?.checked).toBe(true)
    expect(document.getElementById(toggle()!.getAttribute('aria-describedby')!)?.textContent).toBe('已打开，但项目规则现在不允许自动合并')
  })

  it('verifies identity before PATCH and sends only auto_merge with the original version', async () => {
    let finish!: () => void
    verify.mockReturnValueOnce(new Promise<void>((resolve) => { finish = resolve }))
    patch.mockReturnValue(response(permissions(8, true)))
    await open()
    await click(toggle())
    expect(verify).not.toHaveBeenCalled()
    expect(patch).not.toHaveBeenCalled()
    await click(save())
    expect(verify).toHaveBeenCalledOnce()
    expect(patch).not.toHaveBeenCalled()
    await act(async () => finish())
    expect(patch).toHaveBeenCalledExactlyOnceWith({ version: 7, changes: { auto_merge: true } })
  })

  it('replaces the snapshot from a 200 response and disables Save without a success notice', async () => {
    const saved = permissions(8, true, false)
    patch.mockReturnValueOnce(response(saved)).mockReturnValueOnce(response(permissions(9)))
    await open()
    expect(save()?.disabled).toBe(true)
    await click(toggle()); await click(save())
    expect(botSession.state.permissions.lead).toEqual(saved)
    expect(toggle()?.checked).toBe(true)
    expect(dialog().textContent).toContain('已打开，但项目规则现在不允许自动合并')
    expect(save()?.disabled).toBe(true)
    expect(note()).toBeUndefined()
    await click(toggle()); await click(save())
    expect(patch).toHaveBeenLastCalledWith({ version: 8, changes: { auto_merge: false } })
  })

  it('rereads on stale_version and resets the switch to the server value', async () => {
    patch.mockReturnValue(problem(409, 'stale_version', 'stale'))
    await open()
    await click(toggle())
    snapshot = permissions(8, false)
    await click(save())
    expect(reads).toHaveBeenCalledTimes(2)
    expect(botSession.state.permissions.lead.version).toBe(8)
    expect(toggle()?.checked).toBe(false)
    expect(save()?.disabled).toBe(true)
    expect(note()).toBe('权限刚被改过，已刷新，请重新确认')
  })

  it('shows the server error and keeps the draft for retry', async () => {
    patch.mockReturnValue(problem(500, 'internal', '项目暂时不可写'))
    await open()
    await click(toggle()); await click(save())
    expect(note()).toBe('没保存上：项目暂时不可写')
    expect(toggle()?.checked).toBe(true)
    expect(save()?.disabled).toBe(false)
  })

  it('rereads on a permissions event without replacing a dirty draft or silently rebasing its version', async () => {
    patch.mockReturnValue(problem(409, 'stale_version', 'stale'))
    await open()
    await click(toggle())
    snapshot = permissions(8, false)
    await changed()
    expect(reads).toHaveBeenCalledTimes(2)
    expect(botSession.state.permissions.lead.version).toBe(8)
    expect(toggle()?.checked).toBe(true)
    expect(note()).toBe('权限在别处改过，保存时会重新确认')
    await click(save())
    expect(patch).toHaveBeenCalledExactlyOnceWith({ version: 7, changes: { auto_merge: true } })
  })

  it('rereads on a permissions event and uses the fresh snapshot when the form is clean', async () => {
    await open()
    snapshot = permissions(8, true)
    await changed()
    expect(reads).toHaveBeenCalledTimes(2)
    expect(toggle()?.checked).toBe(true)
    expect(save()?.disabled).toBe(true)
    expect(note()).toBeUndefined()
  })
})
