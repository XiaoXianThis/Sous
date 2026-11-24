import { describe, expect, it } from 'vitest'
import { ApiError } from './api'
import { actionError, actionsFor, elapsed, helperStateText } from './helper-tasks'
import { modelProblem, sortModels } from './onboarding'

describe('helper task words', () => {
  it('names every state in Chinese', () => {
    expect(['awaiting_confirm', 'waiting_deps', 'queued', 'running', 'done', 'failed', 'blocked', 'interrupted', 'cancelled', 'merged', 'discarded'].map(helperStateText))
      .toEqual(['待你确认', '等待前序', '排队中', '进行中', '已完成', '失败', '受阻', '已中断', '已取消', '已合并', '已丢弃'])
  })
  it('offers the actions each state allows', () => {
    expect(actionsFor({ state: 'awaiting_confirm', changes: 0 })).toEqual(['confirm', 'cancel'])
    expect(actionsFor({ state: 'running', changes: 0 })).toEqual(['cancel'])
    expect(actionsFor({ state: 'done', changes: 3 })).toEqual(['merge', 'discard'])
    expect(actionsFor({ state: 'merged', changes: 3 })).toEqual(['undo'])
    expect(actionsFor({ state: 'cancelled', changes: 0 })).toEqual([])
  })
  it('counts minutes, stopping when the task ended', () => {
    const t0 = 1_700_000_000_000
    expect(elapsed({ state: 'running', created_at: t0, updated_at: t0 }, t0 + 12 * 60000)).toBe('12 分钟')
    expect(elapsed({ state: 'done', created_at: t0, updated_at: t0 + 65 * 60000 }, t0 + 999 * 60000)).toBe('1 小时 5 分钟')
    // Seconds work too.
    expect(elapsed({ state: 'done', created_at: t0 / 1000, updated_at: t0 / 1000 + 120 }, 0)).toBe('2 分钟')
  })
  it('explains a merge conflict', () => {
    expect(actionError(new ApiError(409, 'conflict', 'x'), 'merge')).toContain('冲突')
  })
})

describe('model onboarding', () => {
  it('puts recommended models first', () => {
    expect(sortModels(['a', 'b', 'c'], ['c', 'zz'])).toEqual([
      { id: 'c', recommended: true }, { id: 'a', recommended: false }, { id: 'b', recommended: false },
    ])
  })
  it('says what to do next for each error', () => {
    expect(modelProblem(new ApiError(401, 'auth', ''), { key_url: 'https://k' })).toMatchObject({ code: 'auth', link: { href: 'https://k' } })
    expect(modelProblem(new ApiError(400, 'base_url', '')).text).toContain('/v1')
    expect(modelProblem(new ApiError(400, 'timeout', ''), { local: true }).text).toContain('还在加载')
    expect(modelProblem(new ApiError(400, 'no_tools', '')).text).toContain('只能聊天')
    expect(modelProblem(new ApiError(400, 'weird', 'boom')).text).toContain('boom')
  })
})
