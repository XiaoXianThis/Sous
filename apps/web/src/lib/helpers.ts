// Helper agents in the local workstation (docs/api/core-desktop-auto-work.md).
import { request } from './api'

export type HelperSource = 'sous' | 'account'

export interface HelperAgent {
  id: string
  name: string
  installed: boolean
  busy?: 'install' | 'uninstall'
  error?: string
  log?: string
  sources: HelperSource[]
  source: HelperSource
  model?: string
  has_key: boolean
  key_env?: string
  can_login: boolean
}

export interface HelpersView {
  agents: HelperAgent[]
  default: string
  network: 'open' | 'limited'
  auto_merge: boolean
  known: boolean
  problem?: string
}

export interface LoginChunk { data: string; offset: number; done: boolean; error?: string }

const enc = (s: string) => encodeURIComponent(s)

export const helpers = {
  get: (refresh = false) => request<HelpersView>('GET', `/api/v1/helpers${refresh ? '?refresh=1' : ''}`),
  update: (body: Partial<Pick<HelpersView, 'default' | 'network' | 'auto_merge'>>) => request<HelpersView>('PUT', '/api/v1/helpers', body),
  setAgent: (id: string, source: HelperSource, model = '') => request<HelpersView>('PUT', `/api/v1/helpers/${enc(id)}`, { source, model }),
  setKey: (id: string, key: string) => request<HelpersView>('PUT', `/api/v1/helpers/${enc(id)}/key`, { key }),
  install: (id: string) => request<HelpersView>('POST', `/api/v1/helpers/${enc(id)}/install`, {}),
  uninstall: (id: string) => request<HelpersView>('POST', `/api/v1/helpers/${enc(id)}/uninstall`, {}),
  login: (id: string) => request<{ session: string }>('POST', `/api/v1/helpers/${enc(id)}/login`, {}),
  loginRead: (sid: string, after: number) => request<LoginChunk>('GET', `/api/v1/helpers/login/${enc(sid)}?after=${after}`),
  loginInput: (sid: string, data: string) => request<{ ok: boolean }>('POST', `/api/v1/helpers/login/${enc(sid)}/input`, { data }),
  loginEnd: (sid: string) => request<{ ok: boolean }>('DELETE', `/api/v1/helpers/login/${enc(sid)}`),
}

export function toBase64(s: string): string {
  const bytes = new TextEncoder().encode(s)
  let bin = ''
  for (const b of bytes) bin += String.fromCharCode(b)
  return btoa(bin)
}

export function fromBase64(s: string): Uint8Array {
  const bin = atob(s)
  const out = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i)
  return out
}

/** The model-source label shown for an agent. */
export function sourceLabel(s: HelperSource): string {
  return s === 'sous' ? '用 Sous 的模型' : '用它自己的账号'
}
