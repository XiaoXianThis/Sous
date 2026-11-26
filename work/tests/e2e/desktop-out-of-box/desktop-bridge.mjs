import { readFile, stat } from 'node:fs/promises'
import { join } from 'node:path'

// Install before navigating to the packaged Hub. The bridge bearer stays in Node.
export async function installDesktopBridge(context, home) {
  async function readPrivate(name) {
    const file = join(home, name)
    const info = await stat(file)
    if (!info.isFile() || (info.mode & 0o777) !== 0o600) throw new Error(`Expected private ${name}`)
    return JSON.parse(await readFile(file, 'utf8'))
  }
  const { origin, grant } = await readPrivate('e2e-login.json')
  const { url, token } = await readPrivate('e2e-bridge.json')
  if (!/^http:\/\/localhost:\d+$/.test(origin) || !/^[\w-]{43}$/.test(grant) ||
      !/^http:\/\/127\.0\.0\.1:\d+\/desktop-bridge$/.test(url) || !/^[a-f0-9]{64}$/.test(token)) {
    throw new Error('Invalid desktop E2E handoff')
  }
  const desktopURL = `${origin}/desktop`
  let login = grant
  await context.exposeBinding('__sousE2EPost', async ({ page, frame }, message) => {
    if (frame !== page.mainFrame() || frame.url() !== desktopURL || typeof message !== 'string' ||
        !message.startsWith('sous.desktop:') || message.length > 4096) throw new Error('Invalid desktop E2E message')
    const { id, action } = JSON.parse(message.slice('sous.desktop:'.length))
    switch (action) {
      case 'status': return { id, auto: Boolean(login), auto_work: true }
      case 'auto-login': {
        const value = login
        login = undefined
        return value ? { id, grant: value } : { id, error: 'Desktop E2E grant already used' }
      }
      case 'notify':
      case 'badge': return { id }
      case 'pick-folder':
      case 'pick-bind':
      case 'auto-bind': {
        const response = await fetch(url, {
          method: 'POST', body: message, headers: { Authorization: `Bearer ${token}` },
          redirect: 'error', signal: AbortSignal.timeout(16000),
        })
        if (!response.ok) return { id, error: `Desktop E2E bridge returned ${response.status}` }
        return response.json()
      }
      default: return { id, error: 'Not available in the desktop E2E bridge' }
    }
  })
  await context.addInitScript(({ desktopURL }) => {
    if (window !== window.top || location.href !== desktopURL) return
    window._wails = {
      invoke(message) {
        if (!message.startsWith('sous.desktop:')) return
        void window.__sousE2EPost(message).then(
          detail => window.dispatchEvent(new CustomEvent('sous-desktop-reply', { detail })),
          () => {
            const { id } = JSON.parse(message.slice('sous.desktop:'.length))
            window.dispatchEvent(new CustomEvent('sous-desktop-reply', { detail: { id, error: 'Desktop E2E bridge unavailable' } }))
          },
        )
      },
    }
  }, { desktopURL })
  return desktopURL
}
