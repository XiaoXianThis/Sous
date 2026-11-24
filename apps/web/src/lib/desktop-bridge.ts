// The desktop shell's bridge (work/specs/autopilot-desktop/implementation.md, 桌面桥).
// Every call is feature-detected: in a browser they do nothing or fall back.
import { prefs } from './prefs'

interface SousDesktop {
  notify?: (title: string, body: string, tag?: string) => void
  setBadge?: (count: number) => void
  openPath?: (kind: 'result' | 'project', id: string) => void
  pickProject?: () => Promise<{ projectId: string } | null>
  exportDiagnostics?: () => Promise<string | null>
}

declare global {
  interface Window {
    sousDesktop?: SousDesktop
  }
}

const bridge = (): SousDesktop | undefined => (typeof window === 'undefined' ? undefined : window.sousDesktop)

export const hasDesktop = () => !!bridge()
export const canPickProject = () => typeof bridge()?.pickProject === 'function'
export const canExportDiagnostics = () => typeof bridge()?.exportDiagnostics === 'function'
export const canOpenPath = () => typeof bridge()?.openPath === 'function'

/** What a notification is about; decides whether the 勿扰 setting lets it through. */
export type NotifyKind = 'notice' | 'ask' | 'failed'

export function allowed(kind: NotifyKind, mode = prefs().notify): boolean {
  if (mode === 'off') return false
  if (mode === 'decisions') return kind === 'ask'
  return true
}

/**
 * A system notification: the desktop's native one, or the browser's when the
 * page is in the background and the user granted it. Returns whether one was shown.
 */
export function notify(kind: NotifyKind, title: string, body: string, tag?: string, onClick?: () => void): boolean {
  if (!allowed(kind)) return false
  const b = bridge()
  const away = typeof document !== 'undefined' && (document.visibilityState !== 'visible' || !document.hasFocus())
  if (b?.notify) {
    if (!away) return false
    b.notify(title, body, tag)
    return true
  }
  if (typeof Notification === 'undefined' || Notification.permission !== 'granted' || !away) return false
  const n = new Notification(title, { body, tag, icon: '/icon.svg' })
  n.onclick = () => {
    window.focus()
    onClick?.()
  }
  return true
}

let lastBadge = -1
export function setBadge(count: number) {
  if (count === lastBadge) return
  lastBadge = count
  bridge()?.setBadge?.(count)
}

export function openPath(kind: 'result' | 'project', id: string) {
  bridge()?.openPath?.(kind, id)
}

/** The native folder picker plus grant; null when cancelled or unavailable. */
export async function pickProject(): Promise<{ projectId: string } | null> {
  const b = bridge()
  if (!b?.pickProject) return null
  return b.pickProject()
}

export async function exportDiagnostics(): Promise<string | null> {
  const b = bridge()
  if (!b?.exportDiagnostics) return null
  return b.exportDiagnostics()
}
