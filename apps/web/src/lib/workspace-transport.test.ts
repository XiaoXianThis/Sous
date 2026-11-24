import { afterEach, expect, it, vi } from 'vitest'
import { detectDirectWorkspace, WorkspaceSocket, workspaceJSON } from './workspace-transport'

const local = { local_workspace: true, logged_in: false, has_passkey: false }
const hosted = { hosted_workspace: true, logged_in: true, has_passkey: true }
const useOrigin = (origin: string) => vi.stubGlobal('location', new URL(origin))
const stampHosted = () => {
  const meta = document.createElement('meta')
  meta.name = 'sous-workspace'
  meta.content = 'hosted'
  document.head.append(meta)
}
const reply = (body: unknown) => vi.fn(async () => Response.json(body))

afterEach(() => {
  document.querySelector('meta[name="sous-workspace"]')?.remove()
  vi.unstubAllGlobals()
})

it('opens a loopback Hub only when /me advertises a local workspace', async () => {
  useOrigin('http://localhost:8787')
  const fetch = reply(local)
  vi.stubGlobal('fetch', fetch)
  await expect(detectDirectWorkspace()).resolves.toEqual(local)
  expect(fetch).toHaveBeenCalledWith('/api/v1/me', expect.objectContaining({
    credentials: 'same-origin', redirect: 'error', cache: 'no-store',
  }))
  vi.stubGlobal('fetch', reply({ logged_in: true, has_passkey: true }))
  await expect(detectDirectWorkspace()).resolves.toBeUndefined()
})

it('requires both an HTTPS hosted shell and a hosted /me response', async () => {
  useOrigin('https://workspace.example')
  const fetch = reply(hosted)
  vi.stubGlobal('fetch', fetch)
  await expect(detectDirectWorkspace()).resolves.toBeUndefined()
  expect(fetch).not.toHaveBeenCalled()
  stampHosted()
  await expect(detectDirectWorkspace()).resolves.toEqual(hosted)
  vi.stubGlobal('fetch', reply(local))
  await expect(detectDirectWorkspace()).resolves.toBeUndefined()
  useOrigin('http://workspace.example')
  await expect(detectDirectWorkspace()).resolves.toBeUndefined()
})

it('treats fetch failure as unavailable with no alternate transport', async () => {
  useOrigin('https://workspace.example')
  stampHosted()
  const fetch = vi.fn(async () => { throw new TypeError('offline') })
  vi.stubGlobal('fetch', fetch)
  await expect(detectDirectWorkspace()).resolves.toBeUndefined()
  expect(fetch).toHaveBeenCalledTimes(1)
})

it.each([
  ['http://localhost:8787', 'ws://localhost:8787'],
  ['https://workspace.example', 'wss://workspace.example'],
])('uses the page origin for HTTP and WebSocket requests (%s)', async (origin, wsOrigin) => {
  useOrigin(origin)
  const fetch = reply({ ok: true })
  vi.stubGlobal('fetch', fetch)
  const opened: string[] = []
  vi.stubGlobal('WebSocket', class { constructor(url: URL) { opened.push(url.href) } })

  await expect(workspaceJSON('POST', '/api/v1/auth/logout')).resolves.toMatchObject({ json: { ok: true } })
  expect(fetch).toHaveBeenCalledExactlyOnceWith(new URL('/api/v1/auth/logout', origin), expect.objectContaining({
    method: 'POST', credentials: 'same-origin', redirect: 'error',
  }))
  await expect(workspaceJSON('POST', 'https://other.example/api/v1/auth/logout')).rejects.toThrow('工作区页面')
  expect(fetch).toHaveBeenCalledTimes(1)
  new WorkspaceSocket('/ws?since=8')
  expect(() => new WorkspaceSocket('https://other.example/ws')).toThrow('工作区页面')
  expect(opened).toEqual([`${wsOrigin}/ws?since=8`])
})
