import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import ConfirmAction, { confirmAction } from './ConfirmAction'
import { BotDialog } from './BotDialogs'

vi.mock('motion/react', async (original) => ({ ...await original<typeof import('motion/react')>(), useReducedMotion: () => true }))
;(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true

let root: Root
let host: HTMLDivElement
const dialog = () => document.querySelector<HTMLElement>('.bc-confirm')!
const button = (text: string) => [...dialog().querySelectorAll('button')].find(b => b.textContent === text)!
const scrims = () => document.querySelectorAll('.bc-scrim')

beforeEach(async () => {
  host = document.createElement('div')
  document.body.append(host)
  root = createRoot(host)
  await act(async () => root.render(<><BotDialog title="成果" icon="report" onClose={vi.fn()}>已有改动</BotDialog><ConfirmAction /></>))
})
afterEach(async () => {
  if (dialog()) await act(async () => button('取消').click())
  act(() => root.unmount())
  host.remove()
})

async function open(run = vi.fn(async () => {})) {
  await act(async () => confirmAction('叫停这个任务？', '已有的改动保留在副本里，不会合并。', '叫停', run))
  return run
}

it('focuses cancel and replaces the underlying dialog’s scrim until dismissed', async () => {
  const run = await open()
  expect(dialog().dataset.state).toBe('open')
  expect(document.activeElement).toBe(button('取消'))
  expect(scrims()).toHaveLength(1)
  expect(document.querySelector('[data-dialog-covered]')?.textContent).toContain('已有改动')
  await act(async () => button('取消').click())
  expect(dialog()).toBeNull()
  expect(scrims()).toHaveLength(1)
  expect(document.querySelector('[data-dialog-covered]')).toBeNull()
  expect(run).not.toHaveBeenCalled()
})

it.each(['Escape', 'scrim'])('cancels via %s without calling the action', async (input) => {
  const run = await open()
  await act(async () => {
    if (input === 'Escape') document.activeElement!.dispatchEvent(new KeyboardEvent('keydown', { key: input, bubbles: true, cancelable: true }))
    else (scrims()[0] as HTMLElement).click()
  })
  expect(dialog()).toBeNull()
  expect(run).not.toHaveBeenCalled()
})

it('disables duplicate submission and closes only when the request succeeds', async () => {
  let finish!: () => void
  const run = await open(vi.fn(() => new Promise<void>(resolve => { finish = resolve })))
  await act(async () => button('叫停').click())
  expect(button('叫停').disabled).toBe(true)
  expect(button('取消').disabled).toBe(true)
  await act(async () => button('叫停').click())
  expect(run).toHaveBeenCalledTimes(1)
  await act(async () => finish())
  expect(dialog()).toBeNull()
})

it('keeps a request error in the dialog and lets the user retry', async () => {
  const run = await open(vi.fn<() => Promise<void>>().mockRejectedValueOnce(new Error('暂时无法叫停')).mockResolvedValueOnce(undefined))
  await act(async () => button('叫停').click())
  expect(dialog().querySelector('[role=alert]')?.textContent).toBe('暂时无法叫停')
  expect(button('叫停').disabled).toBe(false)
  await act(async () => button('叫停').click())
  expect(run).toHaveBeenCalledTimes(2)
  expect(dialog()).toBeNull()
})
