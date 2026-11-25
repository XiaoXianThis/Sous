import { describe, expect, it } from 'vitest'
import type { BotQuotaPool } from './bot-api'
import { deliveryModes, mergeReason, queuePosition, quotaPools, quotaValue, warningPaths, workStatus, workStatusOrder, writableAgent } from './bot-work-view'

const pool: BotQuotaPool = { id: 'shared', label: '共享池', source: 'provider', state: 'normal', config_version: 1,
  active_leases: 1, configured_limit: 2, effective_limit: 2, waiting_count: 0 }

describe('work projections', () => {
  it('ignores unavailable modes and requires actual delivery capability', () => {
    expect(deliveryModes(['interrupt', 'unknown', 'queue', 'queue'])).toEqual(['queue', 'interrupt'])
    expect(writableAgent(undefined)).toBe(false)
    expect(writableAgent({ id: 'worker', state: 'done', delivery_modes: ['queue'] })).toBe(false)
    expect(writableAgent({ id: 'worker', state: 'running', phase: 'waiting_quota', delivery_modes: ['interrupt'] })).toBe(false)
  })

  it('groups the four active phases with running and idle with waits without inventing a code', () => {
    for (const phase of ['preparing', 'verifying', 'recovering', 'draining']) {
      const task = { state: 'running', phase }
      expect(workStatus(task)).toBe(phase)
      expect(workStatusOrder(task, false)).toBe(workStatusOrder({ state: 'running' }, false))
    }
    expect(workStatusOrder({ state: 'running', phase: 'idle' }, false)).toBe(workStatusOrder({ state: 'running', phase: 'waiting_quota' }, false))
    expect(workStatus({ state: 'running', phase: 'adapter_resync' })).toBe('unknown')
    expect(workStatus({ state: '' })).toBeUndefined()
  })

  it('accepts only positive integer queue positions', () => {
    expect(queuePosition(2)).toBe(2)
    for (const value of [undefined, 0, -1, 1.5, '2']) expect(queuePosition(value)).toBeUndefined()
  })

  it('shows only complete quota rows and does not estimate a retry time', () => {
    expect(quotaPools(undefined)).toEqual([])
    expect(quotaPools([{ ...pool, effective_limit: NaN }])).toEqual([])
    expect(quotaValue(pool, 1000)).toBe('1/2')
    expect(quotaValue({ ...pool, active_leases: 0 }, 1000)).toBe('正常')
    expect(quotaValue({ ...pool, state: 'full', waiting_count: 1 }, 1000)).toBe('满 · 排 1')
    expect(quotaValue({ ...pool, state: 'cooldown' }, 1000)).toBe('冷却')
    expect(quotaValue({ ...pool, state: 'cooldown', effective_limit: 1, retry_at: 721_000 }, 1000)).toBe('冷却 12 分 · 已降到 1')
    expect(quotaValue({ ...pool, state: 'unavailable', active_leases: 1, effective_limit: 0 }, 1000)).toBe('不可用')
  })

  it('uses the exact reason when post-merge verification did not finish', () => {
    expect(mergeReason('verify_unproven')).toBe('合并后检查没跑完，分支已保留')
  })

  it('uses the exact reason copy and caps the visible paths without discarding the server count', () => {
    expect(mergeReason('untracked_local_path')).toBe('本地有未跟踪文件挡路')
    expect(mergeReason('verify_failed')).toBe('合并后检查没通过，等你处理')
    expect(mergeReason('writeback_not_confirmed')).toBe('写回结果未确认，分支已保留')
    expect(mergeReason('constructor')).toBe('需要处理')
    const paths = Array.from({ length: 117 }, (_, i) => `src/file-${i}.ts`)
    expect(warningPaths({ paths, path_count: 137 })).toEqual({ paths: paths.slice(0, 100), remaining: 37 })
    expect(warningPaths({ paths: paths.slice(0, 3), path_count: 117 })).toEqual({ paths: paths.slice(0, 3), remaining: 114 })
  })
})
