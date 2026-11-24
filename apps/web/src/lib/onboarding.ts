// Choosing the lead's model (design §1.2): provider presets, the model list,
// local model servers and the error texts with a next step.
import { ApiError, request } from './api'
import { supervisorModelKinds } from './reduce'
import type { SupervisorModelKind } from './types'

export interface ModelPreset {
  id: string
  name: string
  protocol: string
  base_url: string
  key_url?: string
  needs_key: boolean
  local?: boolean
  recommended?: string[]
  efforts?: string[]
}

export interface LocalServer {
  id: string
  name: string
  base_url: string
  models: string[]
}

/** Used when the Hub has no preset route yet (404). */
export const fallbackPresets: ModelPreset[] = [
  { id: 'openai', name: 'OpenAI', protocol: 'openai-responses', base_url: 'https://api.openai.com/v1', key_url: 'https://platform.openai.com/api-keys', needs_key: true, efforts: ['low', 'medium', 'high'] },
  { id: 'anthropic', name: 'Anthropic', protocol: 'anthropic-messages', base_url: 'https://api.anthropic.com', key_url: 'https://console.anthropic.com/settings/keys', needs_key: true },
  { id: 'deepseek', name: 'DeepSeek', protocol: 'openai-chat', base_url: 'https://api.deepseek.com/v1', key_url: 'https://platform.deepseek.com/api_keys', needs_key: true },
  { id: 'openrouter', name: 'OpenRouter', protocol: 'openai-chat', base_url: 'https://openrouter.ai/api/v1', key_url: 'https://openrouter.ai/keys', needs_key: true },
]

export const LOCAL_ID = 'local'
export const CUSTOM_ID = 'custom'

export const kindOf = (protocol: string): SupervisorModelKind =>
  supervisorModelKinds.find((k) => k === protocol) ?? 'openai-chat'

export const protocolText: Record<SupervisorModelKind, string> = {
  'openai-chat': 'OpenAI 兼容（Chat Completions）',
  'openai-responses': 'OpenAI Responses',
  'anthropic-messages': 'Anthropic Messages',
}

export const effortText: Record<string, string> = {
  minimal: '最低', low: '低', medium: '中', high: '高', xhigh: '最高', none: '不推理',
}

/** Recommended models first (in the preset's order), then the rest as listed. */
export function sortModels(models: string[], recommended: string[] = []): { id: string; recommended: boolean }[] {
  const have = new Set(models)
  const rec = recommended.filter((m) => have.has(m))
  const recSet = new Set(rec)
  return [...rec.map((id) => ({ id, recommended: true })), ...models.filter((m) => !recSet.has(m)).map((id) => ({ id, recommended: false }))]
}

export interface ModelProblem {
  code: string
  text: string
  /** A link for the next step, e.g. the provider's key page. */
  link?: { href: string; text: string }
}

/** A failed list or save, in words with what to do next. */
export function modelProblem(e: unknown, preset?: Pick<ModelPreset, 'key_url' | 'local'>): ModelProblem {
  const code = e instanceof ApiError ? e.code : 'network'
  const message = e instanceof ApiError ? e.message : ''
  switch (code) {
    case 'auth':
      return { code, text: '密钥无效或没有权限。请到服务商控制台确认密钥后重新粘贴。', ...(preset?.key_url && { link: { href: preset.key_url, text: '打开控制台' } }) }
    case 'not_found':
      return { code, text: '找不到这个模型。请从列表里选一个，或检查模型名的拼写。' }
    case 'base_url':
      return { code, text: '地址不对。请检查地址末尾是否多写或少写了 /v1。' }
    case 'timeout':
      return { code, text: preset?.local ? '等待超时。本机模型可能还在加载，稍等一会儿再试。' : '等待超时。请检查网络或代理，稍后再试。' }
    case 'no_tools':
      return { code, text: '这个模型不能调用工具，只能聊天，不能当负责人。请换一个带「推荐」标记的模型。' }
    case 'network':
      return { code, text: preset?.local ? '连不上本机模型。请确认 Ollama 或 LM Studio 已经打开。' : '连不上服务。请检查网络和代理设置。' }
    case 'rate_limit':
      return { code, text: '请求太频繁或额度已用完。请稍后再试，或到服务商控制台查看余额。', ...(preset?.key_url && { link: { href: preset.key_url, text: '打开控制台' } }) }
    case 'binding_busy':
      return { code, text: 'Sous 正在回复。请等这一轮结束后再保存。' }
    case 'binding_stale':
      return { code, text: '模型设置已在别处更改。请重新打开设置后再试。' }
    case 'binding_unavailable':
      return { code, text: '没有通过连接测试，原来的设置没有改变。请检查地址、模型和密钥后再试。' }
    default:
      return { code: 'unknown', text: message ? `没有成功：${message}` : '没有成功，请稍后再试。' }
  }
}

const is404 = (e: unknown) => e instanceof ApiError && e.status === 404

export async function loadPresets(): Promise<ModelPreset[]> {
  try {
    const r = await request<{ presets: ModelPreset[] }>('GET', '/api/v1/models/presets')
    // The grid has its own 本机模型 and 自定义 cards; the Hub's entries with
    // those ids would show a second card of the same name.
    const presets = (r.presets ?? []).filter((p) => p.id !== CUSTOM_ID && p.id !== LOCAL_ID)
    return presets.length ? presets : fallbackPresets
  } catch (e) {
    if (is404(e)) return fallbackPresets
    throw e
  }
}

/** Local model servers; none when the route is missing. */
export async function loadLocalServers(): Promise<LocalServer[]> {
  try {
    return (await request<{ servers: LocalServer[] }>('GET', '/api/v1/models/local')).servers ?? []
  } catch {
    return []
  }
}

/** The provider's models; null when the Hub cannot list them (the user types one). */
export async function listModels(body: { protocol: string; base_url: string; api_key?: string; preset?: string }): Promise<string[] | null> {
  try {
    return (await request<{ models: string[] }>('POST', '/api/v1/models/list', body)).models ?? []
  } catch (e) {
    if (is404(e)) return null
    throw e
  }
}
