import { workspaceJSON } from './workspace-transport'

const replyEvent = 'sous-desktop-reply'

type Channel = { postMessage(message: string): void }
type DesktopWindow = Window & { webkit?: { messageHandlers?: { external?: Channel } }; chrome?: { webview?: Channel }; _wails?: { invoke?: (message: string) => void } }
type Reply = { id: number; debug?: boolean; sandbox?: boolean; auto?: boolean; auto_work?: boolean; grant?: string; name?: string; pick?: string; project?: string; path?: string; error?: string }
type Extra = { title?: string; body?: string; tag?: string; count?: number; kind?: string; pick?: string }

let next = 0
let ready = false
let state: Promise<Reply> | undefined

export function desktopPage(): boolean {
  // The desktop shell picks the Hub's loopback port; it checks the exact origin itself.
  return location.protocol === 'http:' && location.hostname === 'localhost' && location.pathname === '/desktop'
}

function getChannel(): Channel | undefined {
  if (!desktopPage()) return
  const w = window as DesktopWindow
  return w.webkit?.messageHandlers?.external ?? w.chrome?.webview ?? (w._wails?.invoke ? { postMessage: message => w._wails?.invoke?.(message) } : undefined)
}

function callDesktop(action: string, code?: string, project?: string, extra?: Extra): Promise<Reply> {
  return new Promise((resolve, reject) => {
    const channel = getChannel()
    if (!channel) { reject(new Error('请在 Sous 桌面主窗口中操作。')); return }
    const id = ++next
    function cleanup() {
      clearTimeout(timer)
      window.removeEventListener(replyEvent, receive)
    }
    function receive(event: Event) {
      const reply = (event as CustomEvent<Reply>).detail
      if (!reply || reply.id !== id) return
      cleanup()
      if (reply.error) reject(new Error(reply.error))
      else resolve(reply)
    }
    const timer = setTimeout(() => {
      cleanup()
      reject(new Error('桌面程序没有响应，请重新打开 Sous 工作台后重试。'))
    }, action === 'auto-bind' || action === 'pick-folder' ? 190_000 : action === 'unlock' || action === 'export-diagnostics' ? 120_000 : 8000)
    window.addEventListener(replyEvent, receive)
    try {
      // These HTTP assets don't load the Wails runtime. Arm its ExecJS queue
      // before requesting the first reply, just like our native sandbox page.
      if (!ready) { channel.postMessage('wails:runtime:ready'); ready = true }
      channel.postMessage('sous.desktop:' + JSON.stringify({ id, action, code, project, ...extra }))
    } catch (e) { cleanup(); reject(e) }
  })
}

export function desktopStatus() {
  return state ??= callDesktop('status').catch((err: unknown) => { state = undefined; throw err })
}

export const showDesktopDebugCode = () => callDesktop('show-code')
export const openDesktopSandbox = () => callDesktop('open-sandbox')

async function redeem(grant?: string) {
  if (!grant) throw new Error('桌面程序没有返回有效的登录授权。')
  const result = await workspaceJSON<{ error?: { message?: string } }>('POST', '/api/v1/auth/desktop', { grant })
  if (result.status !== 200) throw new Error(result.json?.error?.message || '登录未完成，请重试。')
}

export async function unlockDesktop(code?: string) {
  const status = await desktopStatus()
  if (status.debug && code === undefined) throw new Error('此操作需要在正常工作区验证系统身份。调试工作区不支持此验证。')
  await redeem((await callDesktop(status.debug ? 'unlock-debug' : 'unlock', code)).grant)
}

/** Startup login without Touch ID, unless the user turned「启动时需要 Touch ID」on. */
export async function autoUnlockDesktop() {
  await redeem((await callDesktop('auto-login')).grant)
}

export const manageDesktopAutoProject = (id: string, revoke: boolean) => callDesktop(revoke ? 'auto-revoke' : 'auto-bind', undefined, id)

// window.sousDesktop (work/specs/autopilot-desktop/implementation.md, 桌面桥).
function installBridge() {
  if (typeof window === 'undefined' || !desktopPage() || !getChannel() || window.sousDesktop) return
  const quiet = (p: Promise<unknown>) => { p.catch(() => undefined) }
  window.sousDesktop = {
    notify: (title, body, tag) => quiet(callDesktop('notify', undefined, undefined, { title: title.slice(0, 120), body: body.slice(0, 600), tag: tag?.replace(/[^A-Za-z0-9._:-]/g, '').slice(0, 64) || undefined })),
    setBadge: count => quiet(callDesktop('badge', undefined, undefined, { count: Math.max(0, Math.floor(count) || 0) || undefined })),
    openPath: (kind, id) => quiet(callDesktop('open-path', undefined, id, { kind })),
    async pickProject() {
      const picked = await callDesktop('pick-folder')
      if (picked.project) return { projectId: picked.project }
      if (!picked.pick || !picked.name) return null
      const created = await workspaceJSON<{ id?: string; error?: { message?: string } }>('POST', '/api/v1/projects', { name: picked.name })
      if (created.status >= 300 || !created.json?.id) throw new Error(created.json?.error?.message || '无法登记项目。')
      await callDesktop('pick-bind', undefined, created.json.id, { pick: picked.pick })
      return { projectId: created.json.id }
    },
    exportDiagnostics: async () => (await callDesktop('export-diagnostics')).path || null,
  }
}
installBridge()
