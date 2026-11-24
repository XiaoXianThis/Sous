import { request } from './api'

export type AutoProject = { enabled: boolean; ready: boolean; problem?: string }
export type AutoWork = {
  state: 'queued' | 'running' | 'done' | 'blocked' | 'failed' | 'interrupted'
  reason: string
  summary?: string
  baseline_exit?: number
  verify_exit?: number
  changes?: { path: string; operation: 'added' | 'modified' | 'removed' }[]
}
export type AutoPreview = { text?: string; binary?: boolean; truncated?: boolean }
export type AutoFile = { path: string; before: AutoPreview; after: AutoPreview }

export const autoProject = (id: string) => request<AutoProject>('GET', `/api/v1/projects/${encodeURIComponent(id)}/auto-work`)
export const autoTask = (id: string) => request<{ work: AutoWork | null }>('GET', `/api/v1/tasks/${encodeURIComponent(id)}/auto-work`)
export const autoFile = (id: string, index: number) => request<AutoFile>('GET', `/api/v1/tasks/${encodeURIComponent(id)}/auto-work/files/${index}`)

export const autoLog = (id: string) => request<{ text: string }>('GET', `/api/v1/tasks/${encodeURIComponent(id)}/auto-work/log`)
