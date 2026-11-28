import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { ApiError } from '../lib/api'
import { botSession } from '../lib/bot-session'
import type { BotMergeTodo, BotTodo } from '../lib/bot-api'
import { helperApi } from '../lib/helper-tasks'
import ConfirmAction from './ConfirmAction'
import MergeTodoRow from './MergeTodoRow'
import RetryReviewAction, { RetryReviewScope } from './RetryReviewAction'

vi.mock('../lib/bot-session', () => ({ botSession: { todos: vi.fn(async () => []) } }))
;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

const todo: BotTodo = { id: 'todo', kind: 'blocked_change', source_id: 'task', bot_id: 'lead', created_at: 1 }
const selection = { approval_version: 'todo-version', candidate_rev: 2, candidate_oid: 'candidate', candidate_tree_oid: 'tree', target_oid: 'target' }
let el: HTMLElement
let root: Root
const correct = vi.fn()
const details = vi.fn(async (_review?: boolean) => {})
const button = (label: string, scope: ParentNode = el) => [...scope.querySelectorAll<HTMLButtonElement>('button')]
  .find((b) => b.textContent === label)!
const click = (b: HTMLButtonElement) => act(async () => b.click())
const rowError = () => el.querySelector('.bc-todo-error')?.textContent
const confirmation = () => document.querySelector<HTMLElement>('.bc-confirm')!

async function render(candidate: Partial<BotMergeTodo>, twin = false, other = false, show = true, withCorrection = false) {
  const current = { task_id: 'task', revision: 2, path_count: 0, ...candidate }
  await act(async () => root.render(<RetryReviewScope>
    {show && <MergeTodoRow todo={todo} candidate={current} onDetails={details} onCorrect={withCorrection ? correct : undefined}>
      <button type="button">定位</button>
    </MergeTodoRow>}
    {twin && <aside><RetryReviewAction candidate={current} /></aside>}
    {other && <MergeTodoRow todo={{ ...todo, id: 'other' }} candidate={{ ...current, task_id: 'other' }} onDetails={details}>其他候选</MergeTodoRow>}
    <ConfirmAction />
  </RetryReviewScope>))
}

beforeEach(() => {
  el = document.createElement('div'); document.body.append(el)
  root = createRoot(el)
  details.mockClear(); correct.mockClear()
  vi.mocked(botSession.todos).mockReset().mockResolvedValue(undefined)
  vi.spyOn(helperApi, 'get').mockRejectedValue(new Error('fixture has no extra task data'))
})
afterEach(() => {
  act(() => root.unmount()); el.remove()
  vi.restoreAllMocks()
})

describe('merge todo actions', () => {
  it('shows the first reason sentence and only offers correction as the primary action on rejection', async () => {
    const full = `候选夹带标记。<img src=x onerror=alert(1)>${'长'.repeat(90)}`
    await render({ reason: 'review_failed', review_reason: full, approval: true, approval_pin: selection }, false, false, true, true)
    const reason = el.querySelector('details')!
    expect(reason.textContent).toBe('候选夹带标记。')
    await act(async () => { reason.open = true; reason.dispatchEvent(new Event('toggle')) })
    expect(reason.textContent).toBe(full)
    await act(async () => { reason.open = false; reason.dispatchEvent(new Event('toggle')) })
    expect(reason.textContent).toBe('候选夹带标记。')
    expect(el.querySelector('img')).toBeNull()
    expect(button('合并')).toBeUndefined()
    expect(el.textContent).not.toContain('审查已通过')
    expect([...el.querySelectorAll('.bc-primary')].map((b) => b.textContent)).toEqual(['修正'])
    await click(button('修正'))
    expect(correct).toHaveBeenCalledOnce()
    expect(details).not.toHaveBeenCalled()
  })

  it('renders a short review reason without an expander', async () => {
    await render({ reason: 'review_failed', review_reason: '候选夹带标记。' })
    expect(el.querySelector('p.bc-todo-reason')?.textContent).toBe('候选夹带标记。')
    expect(el.querySelector('details.bc-todo-reason')).toBeNull()
  })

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
    expect(button(label).disabled).toBe(true)
    expect(button('丢弃').disabled).toBe(true)
    if (reason === 'conflict') expect(button('查看冲突').disabled).toBe(false)
    await act(async () => fail(new Error('候选已更新')))
    expect(rowError()).toBe('候选已更新')
    await click(button(label))
    expect(request.mock.calls).toEqual([['task', action, 2], ['task', action, 2]])
    expect(rowError()).toBeUndefined()
  })

  const failed = { reason: 'review_failed', candidate_rev: 2, candidate_oid: 'b'.repeat(40), failure_generation: 42 }

  it.each([{}, { candidate_oid: undefined }, { candidate_oid: 'not-an-oid' }, { failure_generation: 0 }, { candidate_rev: 1 }])('does not offer retry without the whole matching pin: %j', async missing => {
    await render(Object.keys(missing).length ? { ...failed, ...missing } : { reason: 'review_failed' })
    expect(button('重新审查')).toBeUndefined()
    expect(button('合并')).toBeUndefined()
    expect(el.querySelector('p.bc-todo-reason')?.textContent).toBe('审查未提供具体原因。')
    expect(el.querySelector('details.bc-todo-reason')).toBeNull()
  })

  it('locks the same pin in the row and details through a 202 and ignores a stale approval', async () => {
    let finish!: (result: { seq: number }) => void
    const submit = vi.spyOn(helperApi, 'retryReview').mockReturnValue(new Promise(resolve => { finish = resolve }))
    vi.spyOn(helperApi, 'get').mockRejectedValue(new Error('fixture does not return extra task data'))
    await render({ ...failed, approval: true, approval_pin: selection }, true)
    const row = el.querySelector('.bc-merge-todo')!, detail = el.querySelector('aside')!
    const rowButton = button('重新审查', row), detailButton = button('重新审查', detail)
    await act(async () => { rowButton.click(); rowButton.click(); detailButton.click() })
    expect(submit).toHaveBeenCalledExactlyOnceWith('task', { candidate_rev: 2, candidate_oid: 'b'.repeat(40), failure_generation: 42 })
    expect(button('正在重新审查…', row).disabled).toBe(true)
    expect(button('正在重新审查…', detail).disabled).toBe(true)
    expect(row.querySelector('.bc-ring')).toBeNull()
    expect(button('合并')).toBeUndefined()
    expect(confirmation()).toBeNull()
    await act(async () => finish({ seq: 7 }))
    expect(botSession.todos).toHaveBeenCalledExactlyOnceWith(false, true)
    expect(button('正在重新审查…', row).disabled).toBe(true)
  })

  it('blocks an already-open discard confirmation until the same candidate refresh settles', async () => {
    let accept!: (result: { seq: number }) => void
    const submit = vi.spyOn(helperApi, 'retryReview').mockReturnValue(new Promise(resolve => { accept = resolve }))
    const discard = vi.spyOn(helperApi, 'deliveryAction').mockResolvedValue({ seq: 8 })
    vi.spyOn(helperApi, 'get').mockRejectedValue(new Error('no extra task data'))
    const refresh = vi.mocked(botSession.todos)
    let finishRefresh!: () => void
    refresh.mockReturnValueOnce(new Promise<void>(resolve => { finishRefresh = resolve }))
    await render(failed, true, true)
    const row = el.querySelector('[data-bot-row="todo"]')!
    const other = el.querySelector('[data-bot-row="other"]')!
    await click(button('丢弃', row)) // callback now holds the original render's closure
    await click(button('重新审查', el.querySelector('aside')!))
    expect(submit).toHaveBeenCalledTimes(1)
    expect(button('丢弃', row).disabled).toBe(true)
    expect(button('丢弃', other).disabled).toBe(false)
    expect(button('重新审查', other).disabled).toBe(false)
    await click(button('查看详情', row))
    expect(details).toHaveBeenCalledWith(true)
    await click(button('丢弃', confirmation()))
    expect(discard).not.toHaveBeenCalled()
    expect(confirmation().querySelector('[role=alert]')?.textContent).toBe('候选操作正在提交，请稍后再试。')
    await act(async () => accept({ seq: 7 }))
    expect(refresh).toHaveBeenCalled()
    expect(button('丢弃', row).disabled).toBe(true)
    expect(button('丢弃', other).disabled).toBe(false)
    await click(button('丢弃', confirmation()))
    expect(discard).not.toHaveBeenCalled()
    await act(async () => finishRefresh())
    expect(button('丢弃', row).disabled).toBe(false)
    expect(button('正在重新审查…', row).disabled).toBe(true)
    await click(button('丢弃', confirmation()))
    await act(async () => { await vi.waitFor(() => expect(confirmation()).toBeNull()) })
    expect(discard).toHaveBeenCalledExactlyOnceWith('task', 'discard', 2)
  })

  it.each([
    ['needs_review', '确认合并'], ['ref_moved', '重排'],
  ] as const)('blocks %s for the same revision across authoritative row changes, but not another candidate', async (reason, action) => {
    let finish!: (result: { seq: number }) => void
    const submit = vi.spyOn(helperApi, 'retryReview').mockReturnValue(new Promise(resolve => { finish = resolve }))
    const requeue = vi.spyOn(helperApi, 'deliveryAction').mockResolvedValue({ seq: 8 })
    const approve = vi.spyOn(helperApi, 'approveMerge').mockResolvedValue({ seq: 8, approval_id: 'next' })
    const readTask = vi.spyOn(helperApi, 'get').mockRejectedValue(new Error('fixture has no additional task data'))
    await render(failed)
    await click(button('重新审查'))
    expect(submit).toHaveBeenCalledTimes(1)
    // Simulate WS arriving before the POST response. The current candidate
    // revision is the same, even if the todo now advertises a different action.
    await render({ reason, approval: true, approval_pin: selection }, false, true)
    const row = el.querySelector('[data-bot-row="todo"]')!
    const other = el.querySelector('[data-bot-row="other"]')!
    const sameAction = button(action, row)
    expect(sameAction.disabled).toBe(true)
    await click(sameAction)
    expect(requeue).not.toHaveBeenCalled()
    expect(approve).not.toHaveBeenCalled()
    const otherAction = button(reason === 'needs_review' ? '合并' : '重排', other)
    expect(otherAction.disabled).toBe(false)
    await click(otherAction)
    if (reason === 'needs_review') {
      expect(details).toHaveBeenCalledExactlyOnceWith(true)
      expect(approve).not.toHaveBeenCalled()
    }
    else expect(requeue).toHaveBeenCalledExactlyOnceWith('other', 'requeue', 2)
    await act(async () => finish({ seq: 9 }))
    expect(readTask).toHaveBeenCalledExactlyOnceWith('task')
    expect(button(action, row).disabled).toBe(false)
  })

  it('also blocks re-review during an in-flight discard and releases the lock on failure', async () => {
    let fail!: (error: Error) => void
    const discard = vi.spyOn(helperApi, 'deliveryAction').mockReturnValue(new Promise((_, reject) => { fail = reject }))
    const submit = vi.spyOn(helperApi, 'retryReview').mockRejectedValue(new Error('fixture stopped'))
    let finishRefresh!: () => void
    vi.mocked(botSession.todos).mockReturnValueOnce(new Promise<void>(resolve => { finishRefresh = resolve }))
    await render(failed, true)
    const row = el.querySelector('[data-bot-row="todo"]')!, detail = el.querySelector('aside')!
    await click(button('丢弃', row))
    await click(button('丢弃', confirmation()))
    expect(discard).toHaveBeenCalledTimes(1)
    expect(button('重新审查', row).disabled).toBe(true)
    expect(button('重新审查', detail).disabled).toBe(true)
    await click(button('重新审查', detail))
    expect(submit).not.toHaveBeenCalled()
    await act(async () => fail(new Error('请求失败')))
    expect(botSession.todos).toHaveBeenCalledExactlyOnceWith(false, true)
    expect(el.querySelector('[data-bot-row="todo"]')).toBe(row)
    expect(button('合并', row)).toBeUndefined()
    expect(button('确认合并', row)).toBeUndefined()
    expect(button('重新审查', detail).disabled).toBe(true)
    await act(async () => finishRefresh())
    expect(button('重新审查', detail).disabled).toBe(false)
    await click(button('取消', confirmation()))
    await act(async () => { await vi.waitFor(() => expect(confirmation()).toBeNull()) })
    await click(button('重新审查', detail))
    expect(submit).toHaveBeenCalledTimes(1)
  })

  it('keeps the view on 409, invalidates authoritative data, and accepts only a replacement pin', async () => {
    const submit = vi.spyOn(helperApi, 'retryReview').mockRejectedValueOnce(new ApiError(409, 'stale_version', '候选已更新'))
      .mockResolvedValue({ seq: 8 })
    vi.spyOn(helperApi, 'get').mockRejectedValue(new Error('fixture does not return extra task data'))
    await render(failed)
    await click(button('重新审查'))
    expect(button('定位')).toBeDefined()
    expect(button('丢弃').disabled).toBe(false)
    expect(button('合并')).toBeUndefined()
    expect(button('确认合并')).toBeUndefined()
    expect(button('重新审查').disabled).toBe(true)
    expect(el.querySelector('[role=alert]')?.textContent).toBe('候选已更新')
    expect(botSession.todos).toHaveBeenCalledExactlyOnceWith(false, true)
    await render({ ...failed, failure_generation: 44 })
    await click(button('重新审查'))
    expect(submit).toHaveBeenLastCalledWith('task', { candidate_rev: 2, candidate_oid: 'b'.repeat(40), failure_generation: 44 })
  })

  it.each(['removed', 'replaced'] as const)('reconciles a timed-out POST which Hub processed: old candidate %s', async outcome => {
    const retry = vi.spyOn(helperApi, 'retryReview').mockRejectedValue(new Error('请求超时'))
    const readTask = vi.spyOn(helperApi, 'get').mockRejectedValue(new Error('fixture has no extra task data'))
    const refresh = vi.mocked(botSession.todos)
    let complete!: () => void
    refresh.mockReturnValueOnce(new Promise<void>(resolve => { complete = resolve }))
    await render({ ...failed, approval: true, approval_pin: selection })
    await click(button('重新审查'))
    expect(refresh).toHaveBeenCalledExactlyOnceWith(false, true)
    expect(readTask).toHaveBeenCalledExactlyOnceWith('task')
    expect(retry).toHaveBeenCalledTimes(1)
    expect(button('丢弃').disabled).toBe(true)
    expect(button('合并')).toBeUndefined()
    expect(button('确认合并')).toBeUndefined()
    expect(el.querySelector('[data-bot-row="todo"]')).not.toBeNull()
    // Only the completed authoritative read changes the visible projection.
    await render({ ...failed, failure_generation: 43 }, false, false, outcome === 'replaced')
    await act(async () => complete())
    expect(retry).toHaveBeenCalledTimes(1)
    expect(el.textContent).not.toContain('请求超时')
    if (outcome === 'removed') expect(el.querySelector('[data-bot-row="todo"]')).toBeNull()
    else expect(button('重新审查').disabled).toBe(false)
  })

  it('retains the original candidate and unlocks after an explicit 503 even if the authority read fails', async () => {
    const retry = vi.spyOn(helperApi, 'retryReview').mockRejectedValue(new ApiError(503, 'unavailable', '服务暂不可用'))
    vi.spyOn(helperApi, 'get').mockRejectedValue(new Error('task read unavailable'))
    const refresh = vi.mocked(botSession.todos)
    let failRead!: (error: Error) => void
    refresh.mockReturnValueOnce(new Promise<void>((_, reject) => { failRead = reject }))
    await render({ ...failed, approval: true, approval_pin: selection })
    const row = el.querySelector('[data-bot-row="todo"]')!
    await click(button('重新审查'))
    expect(button('丢弃').disabled).toBe(true)
    expect(refresh).toHaveBeenCalledExactlyOnceWith(false, true)
    await act(async () => failRead(new Error('todo read unavailable')))
    expect(el.querySelector('[data-bot-row="todo"]')).toBe(row)
    expect(row.querySelector('[role=alert]')?.textContent).toBe('服务暂不可用')
    expect(button('重新审查').disabled).toBe(false)
    expect(button('丢弃').disabled).toBe(false)
    expect(button('合并')).toBeUndefined()
    expect(button('确认合并')).toBeUndefined()
    expect(retry).toHaveBeenCalledTimes(1)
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

  it.each([undefined, { ...selection, candidate_rev: 1 }, { ...selection, approval_version: undefined }])('requires a matching pin to offer the merge shortcut', async (approval_pin) => {
    await render({ reason: 'needs_review', approval: true, approval_pin })
    expect(button('合并')).toBeUndefined()
    await click(button('查看改动'))
    expect(details.mock.calls).toEqual([[true]])
  })

  it('opens the existing review preview instead of posting the todo projection', async () => {
    const approve = vi.spyOn(helperApi, 'approveMerge')
    await render({ reason: 'needs_review', approval: true, approval_pin: { ...selection, approval_version: 'todo-version' } })
    await click(button('合并'))
    expect(details).toHaveBeenCalledExactlyOnceWith(true)
    expect(approve).not.toHaveBeenCalled()
    expect(confirmation()).toBeNull()
  })

  it('does not discard on cancel, and retries a failed confirmed discard', async () => {
    const request = vi.spyOn(helperApi, 'deliveryAction')
      .mockRejectedValueOnce(new Error('请求失败')).mockResolvedValue({ seq: 2 })
    await render({ reason: 'ref_moved' })
    await click(button('丢弃'))
    expect(confirmation().textContent).toContain('候选分支会保留')
    await click(button('取消', confirmation()))
    await act(async () => { await vi.waitFor(() => expect(confirmation()).toBeNull()) })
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
