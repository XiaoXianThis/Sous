import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { helperApi, refreshHelper, resetHelpers, useHelpers, type HelperTask, type MergeSelection } from '../lib/helper-tasks'
import { ResultDialog } from './BotDialogs'
import MergeTodoRow from './MergeTodoRow'
import { RetryReviewScope } from './RetryReviewAction'

const verify = vi.hoisted(() => vi.fn())
vi.mock('../lib/workspace-passkey', () => ({ workspacePasskey: verify }))
;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

const git: MergeSelection = { candidate_rev: 2, candidate_oid: 'candidate', candidate_tree_oid: 'tree', target_oid: 'target', approval_version: 'Opaque / Git + 01=' }
const nonGit: MergeSelection = { candidate_rev: 3, manifest_digest: 'digest', approval_version: 'Opaque / Directory + 01=' }
const next = { ...git, approval_version: 'Opaque / Git + 02=' }
const staleNotice = '审批信息已更新，请重新查看并确认。'
const task = (approval?: MergeSelection, extra?: Partial<NonNullable<HelperTask['merge']>>): HelperTask => ({
  id: 'task', project_id: 'site', thread_id: '', topic_id: '', kind: '', title: '修复登录', state: 'done',
  changes: 1, verify_exit: 0, helper: 'codex', created_at: 1, updated_at: 2,
  merge: { state: 'ready', candidate_rev: 2, target_branch: 'main', approval, ...extra },
})
const problem = (status: number, code: string, message = '') => Response.json({ error: { code, message } }, { status })
const accepted = () => Response.json({ approval_id: 'approval', seq: 7 }, { status: 202 })
let el: HTMLElement
let root: Root
let close: ReturnType<typeof vi.fn>
const button = (name: string) => [...document.querySelectorAll<HTMLButtonElement>('.bc-foot button')].find((item) => item.textContent === name)
const status = () => document.querySelector('.bc-foot [role=status]')?.textContent

function hub(post: (body: unknown) => Response | Promise<Response>, get: () => HelperTask = () => task()) {
  return vi.spyOn(globalThis, 'fetch').mockImplementation(async (url, options) => {
    const path = new URL(String(url), location.origin).pathname
    if (path === '/api/v1/tasks/task/auto-work') return Response.json({ work: null })
    if (path === '/api/v1/auto-tasks/task' && options?.method === 'GET') return Response.json(get())
    if ((path === '/api/v1/auto-tasks/task/merge' || path === '/api/v1/auto-tasks/task/delivery-action') && options?.method === 'POST') {
      return post(JSON.parse(new TextDecoder().decode(options.body as Uint8Array)))
    }
    throw new Error(`Unexpected fixture path ${path}`)
  })
}

function Harness({ initial, withTodo }: { initial: HelperTask; withTodo?: boolean }) {
  const view = useHelpers().tasks[initial.id] ?? initial
  return <RetryReviewScope>
    {withTodo && <MergeTodoRow todo={{ id: 'todo', kind: 'blocked_change', source_id: 'task', bot_id: 'lead', created_at: 1 }}
      candidate={{ task_id: 'task', revision: 3, reason: 'ref_moved', path_count: 0 }} onDetails={async () => {}}>待办</MergeTodoRow>}
    <ResultDialog task={view} botId="lead" onClose={close} />
  </RetryReviewScope>
}
async function render(initial: HelperTask, withTodo = false) { await act(async () => root.render(<Harness initial={initial} withTodo={withTodo} />)) }
async function merge() { await act(async () => button('合并')?.click()) }

beforeEach(() => {
  el = document.createElement('div'); document.body.append(el)
  root = createRoot(el)
  close = vi.fn()
  verify.mockReset().mockResolvedValue(undefined)
})
afterEach(() => {
  act(() => root.unmount()); el.remove()
  resetHelpers()
  vi.restoreAllMocks()
})

describe('ordinary-directory review refresh', () => {
  const pin = { candidate_rev: 3, manifest_digest: 'a'.repeat(64), invalidation_generation: 'b'.repeat(64) }
  const ready = task(undefined, { state: 'blocked', candidate_rev: 3, target_branch: undefined, review_refresh: pin })
  const action = () => button('按新规则重新审查')
  const click = () => act(async () => action()?.click())
  const noQueueClaim = () => expect(status()).not.toMatch(/已排队重新审查|正在重新审查/)

  it('shares the candidate lock with the todo during submission and does not infer a queue from 202', async () => {
    let respond!: (value: Response) => void
    const post = vi.fn(() => new Promise<Response>((resolve) => { respond = resolve }))
    const get = vi.fn(() => task(undefined, { state: 'queued', candidate_rev: 3 }))
    hub(post, get)
    await render(ready, true)
    expect(status()).toBe('审查通过后，仍需你确认合并。')
    expect(button('合并')).toBeUndefined()
    const requeue = [...el.querySelectorAll<HTMLButtonElement>('.bc-todo-action')].find((b) => b.textContent === '重排')!
    await act(async () => { action()?.click(); requeue.click() })
    expect(post).toHaveBeenCalledExactlyOnceWith({ action: 'refresh_review', ...pin })
    expect(requeue.disabled).toBe(true)
    expect(action()?.disabled).toBe(true)
    expect(status()).toBe('正在提交…')
    expect(get).not.toHaveBeenCalled()
    await act(async () => respond(Response.json({ seq: 9 }, { status: 202 })))
    expect(get).toHaveBeenCalledOnce()
    expect(requeue.disabled).toBe(false)
    expect(action()).toBeUndefined()
    noQueueClaim()
    expect(post).toHaveBeenCalledOnce()
  })

  it('does not activate a new approval delivered to the old preview', async () => {
    const post = vi.fn().mockReturnValueOnce(Response.json({ seq: 9 }, { status: 202 })).mockImplementation(accepted)
    hub(post, () => task(nonGit, { candidate_rev: 3 }))
    await render(ready)
    await click()
    expect(button('合并')).toBeUndefined()
    expect(status()).toBe(staleNotice)
    expect(post.mock.calls).toEqual([[{ action: 'refresh_review', ...pin }]])
    await act(async () => root.render(null))
    await render(ready)
    expect(post).toHaveBeenCalledOnce()
    await merge()
    expect(post.mock.calls).toEqual([[{ action: 'refresh_review', ...pin }], [nonGit]])
  })

  it.each([
    ['stale_version', staleNotice],
    ['verify_unproven', '合并后检查没跑完，分支已保留'],
  ])('keeps inline feedback on 409 %s, rereads and never resubmits the old pin', async (code, notice) => {
    const get = vi.fn(() => ready)
    const post = vi.fn(() => problem(409, code, '执行命令以恢复'))
    hub(post, get)
    await render(ready)
    await click()
    expect(get).toHaveBeenCalledOnce()
    expect(status()).toBe(notice)
    expect(action()).toBeUndefined()
    expect(button('合并')).toBeUndefined()
    expect(document.querySelector('.bc-foot')?.textContent).not.toContain('执行命令')
    noQueueClaim()
    await click()
    expect(post).toHaveBeenCalledOnce()
  })

  it('uses the persisted phase across a reopen and follows the failure projection', async () => {
    let current = task(undefined, { state: 'queued', candidate_rev: 3, review_refresh_pending: 'queued' })
    const post = vi.fn(() => Response.json({ seq: 9 }, { status: 202 }))
    hub(post, () => current)
    await render(ready)
    await click()
    expect(status()).toBe('已排队重新审查')
    expect(action()).toBeUndefined()
    expect(button('合并')).toBeUndefined()
    await act(async () => root.render(null))
    await render(ready)
    expect(status()).toBe('已排队重新审查')
    current = task(undefined, { state: 'reviewing', candidate_rev: 3, review_refresh_pending: 'reviewing' })
    await act(async () => { await refreshHelper('task') })
    expect(status()).toBe('正在重新审查')
    expect(action()).toBeUndefined()
    expect(button('合并')).toBeUndefined()
    current = task(undefined, { state: 'blocked', candidate_rev: 3, blocked_code: 'verify_unproven' })
    await act(async () => { await refreshHelper('task') })
    expect(status()).toBe('合并后检查没跑完，分支已保留')
    expect(document.querySelectorAll('.bc-foot button')).toHaveLength(0)
    expect(post).toHaveBeenCalledOnce()
  })

  it('does not revive a previously open approval after observing re-review', async () => {
    let current = task(undefined, { state: 'reviewing', candidate_rev: 3, review_refresh_pending: 'reviewing' })
    const post = vi.fn()
    hub(post, () => current)
    await render(task(nonGit, { candidate_rev: 3 }))
    expect(button('合并')).toBeDefined()
    await act(async () => { await refreshHelper('task') })
    expect(status()).toBe('正在重新审查')
    expect(button('合并')).toBeUndefined()
    current = task({ ...nonGit, approval_version: 'new-review' }, { candidate_rev: 3 })
    await act(async () => { await refreshHelper('task') })
    expect(status()).toBe(staleNotice)
    expect(button('合并')).toBeUndefined()
    expect(post).not.toHaveBeenCalled()
  })

  it('does not show a recovery or command action for verify_unproven', async () => {
    const post = vi.fn()
    hub(post)
    await render(task(undefined, { state: 'blocked', blocked_code: 'verify_unproven' }))
    expect(status()).toBe('合并后检查没跑完，分支已保留')
    expect(document.querySelectorAll('.bc-foot button')).toHaveLength(0)
    expect(post).not.toHaveBeenCalled()
  })
})

it('folds the authorized transcript as literal text without substituting the legacy summary', async () => {
  const transcript_tail = '过程 **原文**\n<img src=x onerror=alert(1)>\n最后一行'
  const get = hub(vi.fn(), () => ({ ...task(), transcript_tail, summary: '旧过程摘要' }))
  await act(async () => { await refreshHelper('task') })
  await render(task())
  expect(get.mock.calls.some(([url, init]) => new URL(String(url), location.origin).pathname === '/api/v1/auto-tasks/task' && init?.method === 'GET')).toBe(true)
  const fold = document.querySelector<HTMLDetailsElement>('.bc-result-body details.bc-tool-fold')!
  expect(fold.open).toBe(false)
  expect(fold.querySelector('summary')?.textContent).toBe('执行过程')
  expect(fold.querySelector('pre')?.textContent).toBe(transcript_tail)
  expect(fold.querySelector('img,strong')).toBeNull()
  expect(document.querySelector('.bc-result-body')?.textContent).not.toContain('旧过程摘要')
  act(() => { fold.open = true })
  expect(fold.open).toBe(true)
})

describe('merge.state display', () => {
  it.each([
    ['branch_intended', '排队合并'], ['queued', '排队合并'], ['reviewing', '合并前检查中'],
    ['apply_intended', '合并中'], ['uncertain', '写回结果未确认，分支已保留'], ['blocked', '受阻'],
    ['conflict', '合并有冲突'], ['merged', '已合并'], ['rejected', '已放弃合并'], ['superseded', '已被新的结果替代'],
  ] as const)('maps %s exactly without approval', async (state, text) => {
    hub(vi.fn())
    await render(task(undefined, { state, target_branch: undefined }))
    expect(status()).toBe(text)
    expect(document.querySelectorAll('.bc-foot button')).toHaveLength(0)
  })

  it('shows the target branch when the merge snapshot says merged', async () => {
    hub(vi.fn())
    await render(task(undefined, { state: 'merged' }))
    expect(status()).toBe('已合并到 main')
  })

  it('shows the original unknown state as a tip without inferring from the task state', async () => {
    hub(vi.fn())
    await render({ ...task(undefined, { state: 'future_state', blocked_code: 'verify_failed' }), state: 'merged' })
    expect(status()).toBe('需要处理')
    expect(document.querySelector('.bc-foot [role=status]')?.getAttribute('data-tip')).toBe('future_state')
    expect(document.querySelectorAll('.bc-foot button')).toHaveLength(0)
  })
})

it('lists the original task, conflict follow-up, and retained candidate in details', async () => {
  hub(vi.fn())
  const original = task(undefined, { state: 'superseded', branch_ref: 'refs/heads/sous/old', continuation_task_id: 'task' })
  const get = vi.spyOn(helperApi, 'get').mockResolvedValue({ ...original, id: 'original', title: '原始改动' })
  await render({ ...task(undefined, { state: 'merged' }), follows: 'original', title: '解决冲突' })
  expect(get).toHaveBeenCalledExactlyOnceWith('original')
  const details = document.querySelector('[aria-label="冲突处理关联任务"]')
  expect(details?.textContent).toContain('原任务：原始改动 · original')
  expect(details?.textContent).toContain('跟进任务：解决冲突 · task')
  expect(details?.textContent).toContain('原候选：第 2 版 · refs/heads/sous/old · 已被取代')
})

describe('P3 result approval', () => {
  it.each([
    ['Git with three OIDs', git],
    ['non-Git without a target_oid', nonGit],
    ['a projection with an explicit null', { ...git, manifest_digest: null }],
  ])('sends the exact selection after the existing recent-auth challenge (%s)', async (_, selection) => {
    const post = vi.fn().mockReturnValueOnce(problem(401, 'reauth')).mockImplementation(() => {
      expect(verify).toHaveBeenCalledOnce()
      return accepted()
    })
    hub(post)
    const target_branch = selection.target_oid ? 'main' : undefined
    await render(task(selection, { target_branch }))
    expect(status()).toBe('审查已通过，等你确认合并')
    await merge()
    expect(post.mock.calls).toEqual([[selection], [selection]])
    expect(button('已排队')?.disabled).toBe(true)
    expect(button('合并')).toBeUndefined()
    expect(status()).toBe('已确认 · 排队合并')
    expect(document.querySelector('.bc-foot')?.textContent).not.toContain('已合并')
  })

  it('keeps the displayed pins when a background GET returns a different approval', async () => {
    const post = vi.fn(() => accepted())
    hub(post, () => task({ ...next, target_oid: 'new-target' }))
    await render(task(git))
    await act(async () => { await refreshHelper('task') })
    await merge()
    expect(post.mock.calls).toEqual([[git]])
  })

  it('does not turn an already open read-only preview into a confirmation', async () => {
    const post = vi.fn(() => accepted())
    hub(post, () => task(next))
    await render(task())
    await act(async () => { await refreshHelper('task') })
    expect(status()).toBe(staleNotice)
    expect(button('合并')).toBeUndefined()
    expect(post).not.toHaveBeenCalled()
  })

  it.each(['stale_version', 'needs_review'])('invalidates this confirmation on 409 (%s) and requires reopening', async (code) => {
    const get = vi.fn(() => task(next))
    const post = vi.fn().mockReturnValueOnce(problem(409, code)).mockReturnValueOnce(accepted())
    hub(post, get)
    await render(task(git))
    await merge()
    expect(get).toHaveBeenCalledOnce()
    expect(post.mock.calls).toEqual([[git]])
    expect(status()).toBe(staleNotice)
    expect(button('合并')).toBeUndefined()
    await merge()
    expect(post.mock.calls).toEqual([[git]])
    await act(async () => root.render(null))
    await render(task(git))
    expect(post.mock.calls).toEqual([[git]])
    await merge()
    expect(post.mock.calls).toEqual([[git], [next]])
    expect(status()).toBe('已确认 · 排队合并')
  })

  it.each([undefined, ''])('invalidates a preview with a missing or empty token (%s) without posting', async (approval_version) => {
    const get = vi.fn(() => task(nonGit))
    const post = vi.fn(() => accepted())
    hub(post, get)
    await render(task({ ...nonGit, approval_version }))
    expect(get).toHaveBeenCalledOnce()
    expect(status()).toBe(staleNotice)
    expect(button('合并')).toBeUndefined()
    expect(post).not.toHaveBeenCalled()
    await act(async () => root.render(null))
    await render(task())
    expect(post).not.toHaveBeenCalled()
    await merge()
    expect(post.mock.calls).toEqual([[nonGit]])
  })

  it('shows the authoritative queue state after a successful approval and refresh', async () => {
    hub(accepted, () => task(undefined, { state: 'queued' }))
    await render(task(git))
    await merge()
    expect(status()).toBe('已确认 · 排队合并')
    expect(button('已排队')?.disabled).toBe(true)
    await act(async () => { await refreshHelper('task') })
    expect(status()).toBe('排队合并')
    expect(document.querySelectorAll('.bc-foot button')).toHaveLength(0)
  })

  it('uses a server error message and re-enables the action', async () => {
    hub(() => problem(500, 'internal', '项目暂时不可写'))
    await render(task(git))
    await merge()
    expect(status()).toBe('没合上：项目暂时不可写')
    expect(button('合并')?.disabled).toBe(false)
  })

  it('renders a blocked reason but no legacy merge action without approval', async () => {
    const post = vi.fn()
    hub(post)
    await render(task(undefined, { state: 'blocked', blocked_code: 'verify_failed' }))
    expect(status()).toBe('合并后检查没通过，等你处理')
    expect(document.querySelectorAll('.bc-foot button')).toHaveLength(0)
    expect(post).not.toHaveBeenCalled()
  })

  it('only closes the dialog on 稍后', async () => {
    const post = vi.fn()
    hub(post)
    await render(task(git))
    await act(async () => button('稍后')?.click())
    expect(close).toHaveBeenCalledOnce()
    expect(post).not.toHaveBeenCalled()
  })
})
