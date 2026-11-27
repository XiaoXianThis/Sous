import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { BotMergeTodo, BotTodo } from '../lib/bot-api'
import { helperApi } from '../lib/helper-tasks'
import ConfirmAction from './ConfirmAction'
import MergeTodoRow from './MergeTodoRow'

vi.mock('../lib/bot-session', () => ({ botSession: { todos: vi.fn(async () => []) } }))
;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

const todo: BotTodo = { id: 'todo', kind: 'blocked_change', source_id: 'task', bot_id: 'lead', created_at: 1 }
const selection = { candidate_rev: 2, candidate_oid: 'candidate', candidate_tree_oid: 'tree', target_oid: 'target' }
let el: HTMLElement
let root: Root
const details = vi.fn(async (_review?: boolean) => {})
const button = (label: string, scope: ParentNode = el) => [...scope.querySelectorAll<HTMLButtonElement>('button')]
  .find((b) => b.textContent === label)!
const click = (b: HTMLButtonElement) => act(async () => b.click())
const rowError = () => el.querySelector('.bc-todo-error')?.textContent
const confirmation = () => document.querySelector<HTMLElement>('.bc-confirm')!

async function render(candidate: Partial<BotMergeTodo>) {
  await act(async () => root.render(<>
    <MergeTodoRow todo={todo} candidate={{ task_id: 'task', revision: 2, path_count: 0, ...candidate }} onDetails={details}>
      <button type="button">定位</button>
    </MergeTodoRow>
    <ConfirmAction />
  </>))
}

beforeEach(() => {
  el = document.createElement('div'); document.body.append(el)
  root = createRoot(el)
  details.mockClear()
})
afterEach(() => {
  act(() => root.unmount()); el.remove()
  vi.restoreAllMocks()
})

describe('merge todo actions', () => {
  it.each([
    ['conflict', false, ['交给负责人解决', '查看冲突', '丢弃'], '交给负责人解决'],
    ['ref_moved', false, ['重排', '丢弃'], '重排'],
    ['needs_review', false, ['查看改动', '丢弃'], '查看改动'],
    ['needs_review', true, ['合并', '查看改动', '丢弃'], '合并'],
    ...['tracked_local_changes', 'untracked_local_path', 'mixed_local_changes', 'local_path_already_exists', 'original_changed', 'writeback_not_confirmed', 'recovery_evidence_incomplete', 'future'].map(
      (reason) => [reason, false, ['查看详情', '丢弃'], undefined] as const),
  ] as const)('shows actions for %s (approved=%s)', async (reason, approval, labels, primary) => {
    await render({ reason, approval, approval_pin: approval ? selection : undefined })
    expect([...el.querySelectorAll('.bc-todo-action')].map((b) => b.textContent)).toEqual(labels)
    expect([...el.querySelectorAll('.bc-todo-action.bc-primary')].map((b) => b.textContent)).toEqual(primary ? [primary] : [])
  })

  it.each([
    ['conflict', '交给负责人解决', 'resolve_conflict'], ['ref_moved', '重排', 'requeue'],
  ] as const)('sends the pinned revision for %s and permits retry', async (reason, label, action) => {
    let fail!: (reason: Error) => void
    const request = vi.spyOn(helperApi, 'deliveryAction')
      .mockReturnValueOnce(new Promise((_, reject) => { fail = reject })).mockResolvedValue({ seq: 1 })
    await render({ reason })
    await click(button(label))
    expect(button(label).querySelector('.bc-ring')).not.toBeNull()
    expect([...el.querySelectorAll<HTMLButtonElement>('.bc-todo-action')].every((b) => b.disabled)).toBe(true)
    await act(async () => fail(new Error('候选已更新')))
    expect(rowError()).toBe('候选已更新')
    await click(button(label))
    expect(request.mock.calls).toEqual([['task', action, 2], ['task', action, 2]])
    expect(rowError()).toBeUndefined()
  })

  it('opens the shared conflict path popover', async () => {
    await render({ reason: 'conflict', paths: ['todo.go'], path_count: 2 })
    await click(button('查看冲突'))
    expect(document.querySelector('[aria-label="文件路径"]')?.textContent).toBe('todo.go')
    expect(document.querySelector('.bc-work-paths')?.textContent).toContain('另有 1 个')
    expect(details).not.toHaveBeenCalled()
  })

  it.each([
    ['needs_review', false, '查看改动', true], ['needs_review', true, '查看改动', true],
    ['original_changed', false, '查看详情', false],
  ] as const)('opens the correct details tab for %s (approved=%s)', async (reason, approval, label, review) => {
    await render({ reason, approval })
    await click(button(label))
    expect(details.mock.calls).toEqual([[review]])
  })

  it.each([undefined, { ...selection, candidate_rev: 1 }])('requires a matching pin to offer direct approval', async (approval_pin) => {
    await render({ reason: 'needs_review', approval: true, approval_pin })
    expect(button('合并')).toBeUndefined()
    await click(button('查看改动'))
    expect(details.mock.calls).toEqual([[true]])
  })

  it('sends the displayed pin, not a replacement for the same revision after requeue', async () => {
    const get = vi.spyOn(helperApi, 'get')
    const approve = vi.spyOn(helperApi, 'approveMerge')
      .mockRejectedValueOnce(new Error('目标已移动')).mockResolvedValue({ seq: 1, approval_id: 'approval' })
    await render({ reason: 'needs_review', approval: true, approval_pin: selection })
    await click(button('合并'))
    expect(rowError()).toBe('目标已移动')
    const replacement = { ...selection, target_oid: 'new-target' }
    await render({ reason: 'needs_review', approval: true, approval_pin: replacement })
    await click(button('合并'))
    expect(get).not.toHaveBeenCalled()
    expect(approve.mock.calls).toEqual([['task', selection], ['task', replacement]])
    expect(rowError()).toBeUndefined()
  })

  it('does not discard on cancel, and retries a failed confirmed discard', async () => {
    const request = vi.spyOn(helperApi, 'deliveryAction')
      .mockRejectedValueOnce(new Error('请求失败')).mockResolvedValue({ seq: 2 })
    await render({ reason: 'ref_moved' })
    await click(button('丢弃'))
    expect(confirmation().textContent).toContain('候选分支会保留')
    await click(button('取消', confirmation()))
    expect(request).not.toHaveBeenCalled()
    await click(button('丢弃'))
    await click(button('丢弃', confirmation()))
    expect(confirmation().querySelector('[role=alert]')?.textContent).toBe('请求失败')
    expect(rowError()).toBe('请求失败')
    await click(button('丢弃', confirmation()))
    await act(async () => { await vi.waitFor(() => expect(confirmation()).toBeNull()) })
    expect(request.mock.calls).toEqual([['task', 'discard', 2], ['task', 'discard', 2]])
    expect(rowError()).toBeUndefined()
  })
})
