// Display preferences kept on this device: how much of the lead's work the chat
// shows, when to notify, and whether the advanced workbench parts are visible.
import { useSyncExternalStore } from 'react'

/** 简洁: messages and cards; 标准: plus the lead's steps; 全部: tool calls, thinking and raw events. */
export type Verbosity = 'brief' | 'standard' | 'all'
/** 全部通知 / 只在需要我决定时通知 / 关闭. */
export type NotifyMode = 'all' | 'decisions' | 'off'

export interface Prefs {
  verbosity: Verbosity
  notify: NotifyMode
  /** Show machines and the scene on the workbench (高级). */
  advanced: boolean
}

const KEY = 'sous.prefs'
const defaults: Prefs = { verbosity: 'brief', notify: 'all', advanced: false }

function read(): Prefs {
  try {
    const v = JSON.parse(localStorage.getItem(KEY) ?? '{}') as Partial<Prefs>
    return {
      verbosity: v.verbosity === 'standard' || v.verbosity === 'all' ? v.verbosity : 'brief',
      notify: v.notify === 'decisions' || v.notify === 'off' ? v.notify : 'all',
      advanced: v.advanced === true,
    }
  } catch {
    return { ...defaults }
  }
}

let current: Prefs = read()
const listeners = new Set<() => void>()

export function prefs(): Prefs {
  return current
}

const muteKey = (projectId = '') => `sous.mute.${projectId || 'supervisor'}`

export function conversationMuted(projectId?: string): boolean {
  try { return localStorage.getItem(muteKey(projectId)) === '1' }
  catch { return false }
}

export function muteConversation(projectId: string, muted: boolean) {
  try { localStorage.setItem(muteKey(projectId), muted ? '1' : '0') }
  catch { /* storage may be unavailable */ }
}

export function setPrefs(patch: Partial<Prefs>) {
  current = { ...current, ...patch }
  try {
    localStorage.setItem(KEY, JSON.stringify(current))
  } catch {
    /* kept for this page only */
  }
  for (const l of listeners) l()
}

/** Reloads from storage (tests). */
export function resetPrefs() {
  current = read()
  for (const l of listeners) l()
}

export function usePrefs(): Prefs {
  return useSyncExternalStore(
    (l) => {
      listeners.add(l)
      return () => listeners.delete(l)
    },
    () => current,
  )
}
