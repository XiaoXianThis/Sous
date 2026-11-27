import { act, type ReactNode } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import type { Bot, BotMessage, BotRelay } from '../lib/bot-api'
import { BotTimelineMessage, toTimelineMessage } from './BotTimelineMessage'

;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

let root: Root
let el: HTMLDivElement
beforeEach(() => {
  el = document.createElement('div')
  document.body.append(el)
  root = createRoot(el)
})
afterEach(() => {
  act(() => root.unmount())
  el.remove()
  vi.restoreAllMocks()
})

async function render(view: ReactNode) { await act(async () => root.render(view)) }

const names = { lead: { id: 'lead', name: 'test-project 负责人' } as Bot }
const request: BotMessage = { id: 'ask', seq: 2, conversation_id: 'sup-main', from: 'user', kind: 'chat',
  body: '请把这句话转给 test-project 的负责人：请回复确认 hello.txt 已合并。不需要修改文件。', authority: 'instruction',
  to: ['bot:sup'], copies: [], about: [], attachments: [], refs: [], urgent: false, wait: false, presentation: 'bubble', legacy: false,
  // The supervisor's own route: it read the message and moved it; it never replied to it.
  receipts: [{ recipient: 'bot:sup', state: 'read', authority: 'instruction' }], created_at: 1 }
const relay: BotRelay = { conversation_id: 'lead-main', message_id: 'copy', recipient: 'bot:lead', state: 'delivered' }

function draw(r: BotRelay, extra: { onJump?: (c: string, m: string) => void; onRetryRelay?: (r: BotRelay, turn: number) => Promise<void> } = {}) {
  const remote = { ...request, relay: r }
  return render(<BotTimelineMessage message={toTimelineMessage(remote)} remote={remote} names={names} grouped={false} readOnly={false}
    onPlan={vi.fn()} onApprove={vi.fn()} onResult={vi.fn()} {...extra} />)
}

it('shows only the relayed state while the lead has not answered, never the supervisor read receipt', async () => {
  await draw(relay)
  const line = el.querySelector('.bc-relay')!
  expect(line.getAttribute('data-receipt-state')).toBe('relayed')
  expect(line.textContent).toContain('已转给 test-project 负责人')
  expect(el.textContent).not.toContain('已回复')
  expect(el.textContent).not.toContain('已读')
  expect(el.querySelectorAll('.bc-receipt')).toHaveLength(1)
})

it('marks replied only from the lead reply, shows it, and jumps to it in the lead conversation', async () => {
  const onJump = vi.fn()
  await draw({ ...relay, state: 'replied', reply_message_id: 'answer', reply: '已核实：hello.txt 已合并到 main（提交 abc123）。', replied_at: 5 }, { onJump })
  const line = el.querySelector('.bc-relay')!
  expect(line.getAttribute('data-receipt-state')).toBe('replied')
  expect(line.textContent).toContain('test-project 负责人 已回复')
  expect(line.querySelector('.bc-relay-reply')?.textContent).toBe('已核实：hello.txt 已合并到 main（提交 abc123）。')
  act(() => line.querySelector('button')!.click())
  expect(onJump).toHaveBeenCalledExactlyOnceWith('lead-main', 'answer')
})

it('falls back to the relayed line when a replied state has no linked reply', async () => {
  await draw({ ...relay, state: 'replied' })
  expect(el.querySelector('.bc-relay')?.getAttribute('data-receipt-state')).toBe('relayed')
  expect(el.textContent).not.toContain('已回复')
})

it('shows the model failure line for the lead and retries the copy once on a double click', async () => {
  let accept!: () => void
  const onRetryRelay = vi.fn((_r: BotRelay, _turn: number) => new Promise<void>((resolve) => { accept = resolve }))
  const failed = { ...relay, state: 'read' as const, model_failure: { turn_no: 4, retryable: true } }
  await draw(failed, { onRetryRelay })
  expect(el.textContent).toContain('未回复 · 模型调用失败')
  expect(el.textContent).toContain('重试会继续处理原消息，不用再发一遍')
  expect(el.textContent).not.toContain('已回复')
  const button = el.querySelector<HTMLButtonElement>('.bc-model-failure button:not(.bc-model-failure-toggle)')!
  act(() => { button.click(); button.click() })
  expect(onRetryRelay).toHaveBeenCalledExactlyOnceWith(failed, 4)
  expect(button.textContent).toBe('正在重试…')
  await act(async () => accept())
  expect(el.querySelector('.bc-relay')?.getAttribute('data-receipt-state')).toBe('relayed')
})

it('names the cause of the lead failure on the moved copy, with details and retry', async () => {
  const onRetryRelay = vi.fn(async () => {})
  const failed = { ...relay, state: 'read' as const, model_failure: { turn_no: 3, retryable: true, cause: 'upstream_error' as const, http_status: 502 } }
  await draw(failed, { onRetryRelay })
  const line = el.querySelector('.bc-model-failure')!
  expect(line.getAttribute('data-cause')).toBe('upstream_error')
  expect(el.querySelector('.bc-model-failure > span')!.textContent).toBe('未回复 · 模型调用失败 · 上游返回 502')
  expect(line.textContent).toContain('test-project 负责人')
  const toggle = el.querySelector<HTMLButtonElement>('.bc-model-failure-toggle')!
  act(() => toggle.click())
  expect(el.querySelector('.bc-model-failure-detail')!.textContent).toContain('重试会继续处理原消息，不用再发一遍')
  await act(async () => el.querySelector<HTMLButtonElement>('.bc-model-failure button:not(.bc-model-failure-toggle)')!.click())
  expect(onRetryRelay).toHaveBeenCalledExactlyOnceWith(failed, 3)
})

it('offers no retry for an unsafe replay of the lead turn', async () => {
  await draw({ ...relay, model_failure: { turn_no: 4, retryable: false } }, { onRetryRelay: vi.fn() })
  expect(el.textContent).toContain('未回复 · 模型调用失败 · 可能已部分执行')
  expect(el.querySelector('.bc-model-failure button')).toBeNull()
})

it('keeps ordinary receipts for a message that was not moved', async () => {
  await render(<BotTimelineMessage message={toTimelineMessage(request)} remote={request} names={names} grouped={false} readOnly={false}
    onPlan={vi.fn()} onApprove={vi.fn()} onResult={vi.fn()} />)
  expect(el.querySelector('.bc-relay')).toBeNull()
  expect(el.querySelector('[data-receipt-state=read]')).not.toBeNull()
})
