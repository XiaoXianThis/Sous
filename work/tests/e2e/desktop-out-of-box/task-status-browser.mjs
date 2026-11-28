import assert from 'node:assert/strict'
import { mkdir } from 'node:fs/promises'
import { join } from 'node:path'
import { chromium } from 'playwright-core'

const [address, evidence] = process.argv.slice(2)
const origin = new URL(address).origin
assert(new URL(origin).hostname === '127.0.0.1' && evidence, 'Provide a loopback Web server and an evidence directory')
await mkdir(evidence, { recursive: true })
const browser = await chromium.launch({ executablePath: process.env.SOUS_TEST_CHROMIUM, headless: true })
const sockets = new Set()
const phases = [
  ['dispatched', 'queued', undefined, '进行中', '排队中'],
  ['checking', 'done', 'verifying', '进行中', '检查中'],
  ['blocked', 'done', 'delivery_blocked', '等你处理', '主干刚变了，需重排', 'ref_moved'],
  ['owner', 'done', 'delivery_blocked', '等你处理', '审查已通过，等你确认合并', 'needs_review'],
  ['merging', 'done', 'merging', '进行中', '合并中'],
  ['merged', 'merged', undefined, '完成', '已合并'],
]
let phase = phases[0], seq = 10, offOrigin = 0
const unexpectedWrites = []
const created = 1_795_000_000_000
const bot = { id: 'lead', kind: 'lead', name: '待办项目负责人', project_id: 'project', profile_version: 1, perm_version: 1 }
const row = { id: 'main', kind: 'main', bot_id: 'lead', project_id: 'project', title: bot.name, archived: false,
  read_only: false, updated_at: created, last_message_seq: 3, unread_count: 0, needs_user_count: 1, running_count: 0 }
const child = { ...row, id: 'child', kind: 'agent', parent_id: 'main', subject_id: 'task', title: 'Codex · 验收状态', read_only: true }
const message = (id, n, kind, body, about = []) => ({ id, seq: n, conversation_id: 'main', kind, body, about, from: 'system',
  to: ['user'], copies: [], authority: 'data', attachments: [], refs: [], urgent: false, wait: false, presentation: 'event',
  legacy: false, receipts: [], created_at: created + n })
const task = [{ type: 'task', id: 'task' }]

try {
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, serviceWorkers: 'block' })
  await context.addInitScript(() => localStorage.setItem('sous.theme', 'light'))
  await context.routeWebSocket('**/*', ws => {
    if (new URL(ws.url()).host !== new URL(origin).host || new URL(ws.url()).pathname !== '/ws') return ws.close()
    sockets.add(ws)
    ws.onClose(() => sockets.delete(ws))
  })
  await context.route('**/*', async route => {
    const url = new URL(route.request().url())
    if (url.origin !== origin) { offOrigin++; return route.abort() }
    if (!url.pathname.startsWith('/api/v1/')) return route.continue()
    const method = route.request().method()
    if (method !== 'GET' && (method !== 'POST' || url.pathname !== '/api/v1/conversations/main/read')) {
      unexpectedWrites.push(`${method} ${url.pathname}`)
      return route.abort()
    }
    const [, state, statusPhase, , , reason] = phase
    const status = { state, phase: statusPhase, has_todo: !!reason }
    const agent = { ...status, id: 'agent', task_id: 'task', delivery_modes: [] }
    const item = { ...agent, id: 'task', agent_id: 'agent', conversation_id: 'child', helper_id: 'codex', title: '验收状态', updated_at: created }
    const todos = [{ id: 'plan', kind: 'plan', bot_id: 'lead', source_id: 'other', conversation_id: 'main', title: '非任务待办', created_at: created }]
    if (reason) todos.push({ id: 'review', kind: 'blocked_change', bot_id: 'lead', source_id: 'task', conversation_id: 'main',
      title: reason === 'needs_review' ? '审查已通过，等你确认合并' : '主干刚变了，需重排', created_at: created,
      merge_todo: { task_id: 'task', revision: 1, reason, approval: reason === 'needs_review', path_count: 1,
        approval_pin: reason === 'needs_review' ? { approval_version: 'e'.repeat(64), candidate_rev: 1, manifest_digest: 'a'.repeat(64) } : undefined } })
    const messages = [message('card', 1, 'delegate', '验收状态', task), message('separator', 2, 'chat', '查看本次任务状态'),
      { ...message('report', 3, 'report', '状态更新', task), report_kind: state === 'merged' ? 'delivery' : 'result', report_state: state, result_summary: '任务成果' }]
    const main = { ...row, task_states: [status], needs_user_count: todos.length }
    const pages = {
      '/me': { logged_in: true, has_passkey: true, local_workspace: true },
      '/capabilities': { supervisor: { state: 'ready' }, local_auto_work: true },
      '/overview': { projects: [], runs: [], nodes: [], schedules: [], tasks: [], approvals: [] },
      '/conversations': { conversations: [main] },
      '/bots': { bots: [bot] },
      '/conversations/main': { conversation: main, bot, children: [child] },
      '/conversations/child': { conversation: { ...child, agent }, bot, children: [] },
      '/conversations/main/messages': { messages, parts: [] },
      '/conversations/child/messages': { messages: [], parts: [] },
      '/conversations/main/read': { conversation_id: 'main', read_seq: 3, unread_count: 0 },
      '/bots/lead/team': { items: state !== 'merged' || url.searchParams.has('include_finished') ? [item] : [], max_parallel: 2,
        queued_count: 0, running_count: 0, machine: { configured_slots: 2, active_leases: 0 } },
      '/bots/lead/work-warnings': { warnings: [] },
      '/quota-pools': { pools: [] },
      '/todos': { todos, counts: { plan: 1, blocked_change: reason ? 1 : 0 } },
    }
    const data = pages[url.pathname.slice('/api/v1'.length)]
    return route.fulfill(data ? { json: { ...data, last_seq: seq } } : { status: 404, json: { code: 'not_found' } })
  })
  const page = await context.newPage()
  const errors = []
  page.on('pageerror', error => errors.push(error.message))
  await page.goto(`${origin}/#/conversation=main`)
  const list = page.locator('[data-bot-row="main"]')
  const anchor = page.locator('[data-task-card="task"]')
  const followUp = page.locator('[data-locate="report"] [data-task-category]')
  const category = (selector, value) => page.waitForFunction(([s, v]) => document.querySelector(s)?.getAttribute('data-task-category') === v,
    [selector, value], { timeout: 10_000 })
  await page.locator('.bc-slot [data-task-category]').first().waitFor()
  for (const next of phases) {
    phase = next
    const [name, , , expected, detail] = phase
    if (name !== 'dispatched') {
      for (const ws of sockets) {
        ws.send(JSON.stringify({ seq: ++seq, type: 'bot.team.changed', ts: created + seq, actor: 'system',
          payload: { bot_id: 'lead', task_id: 'task', reason: 'merge' } }))
        ws.send(JSON.stringify({ seq: ++seq, type: 'bot.todo.changed', ts: created + seq, actor: 'system',
          payload: { conversation_id: 'main', kind: 'blocked_change', todo_id: 'review', action: phase[5] ? 'upsert' : 'remove' } }))
      }
    }
    await category('[data-task-card="task"] [data-task-category]', expected)
    assert.equal(await anchor.count(), 1)
    await anchor.locator('[data-task-category]').filter({ hasText: detail }).waitFor()
    await followUp.filter({ hasText: detail }).waitFor()
    assert.equal(await followUp.getAttribute('data-task-category'), expected)
    if (expected === '完成') {
      await list.locator('[data-task-category]').waitFor({ state: 'detached' })
      await page.getByRole('button', { name: '已完成 1' }).click()
    } else await category('[data-bot-row="main"] [data-task-category]', expected)
    await category('.bc-slot [data-task-category]', expected)
    await page.locator('.bc-slot').filter({ hasText: '验收状态' }).click()
    await category('.bc-chat-header [data-task-category]', expected)
    assert((await page.locator('.bc-chat-header [data-task-category]').innerText()).includes(detail))
    if (name === 'owner') {
      await page.setViewportSize({ width: 390, height: 844 })
      await page.getByRole('button', { name: '团队栏' }).click()
      await page.locator('.bc-team-sheet [data-task-category="等你处理"]').waitFor()
      await page.getByRole('button', { name: '关闭团队' }).click()
      await page.mouse.move(16, 140)
      await page.keyboard.press('Escape')
      await page.getByRole('tooltip').waitFor({ state: 'hidden' })
      await page.locator('.bc-chat-header [data-task-category="等你处理"]').waitFor()
      assert(await page.evaluate(() => document.documentElement.scrollWidth === 390), 'Mobile thread overflows horizontally')
      for (const theme of ['light', 'dark']) {
        await page.evaluate(theme => { document.documentElement.dataset.theme = theme }, theme)
        await page.screenshot({ path: join(evidence, `owner-thread-mobile-${theme}.png`), animations: 'disabled' })
      }
      const tabbar = page.locator('.tabbar')
      for (const label of ['消息', '待办', '现场', '我']) await tabbar.getByRole('button', { name: label, exact: true }).waitFor()
      await tabbar.getByRole('button', { name: '待办', exact: true }).click()
      const approval = page.locator('[data-bot-row="review"]')
      await approval.getByRole('button', { name: '合并', exact: true }).waitFor()
      await approval.getByRole('button', { name: '丢弃', exact: true }).click()
      const confirmation = page.getByRole('dialog', { name: '丢弃这次成果？' })
      await confirmation.getByRole('button', { name: '取消', exact: true }).waitFor()
      assert(await page.evaluate(() => document.documentElement.scrollWidth === 390), 'Mobile confirmation overflows horizontally')
      await page.screenshot({ path: join(evidence, 'owner-todo-mobile-confirm.png'), animations: 'disabled' })
      await confirmation.getByRole('button', { name: '取消', exact: true }).click()
      await confirmation.waitFor({ state: 'hidden' })
      await approval.getByRole('button', { name: '合并', exact: true }).waitFor()
      await tabbar.getByRole('button', { name: '消息', exact: true }).click()
      await category('[data-bot-row="main"] [data-task-category]', expected)
      assert(await page.evaluate(() => document.documentElement.scrollWidth === 390), 'Mobile list overflows horizontally')
      await page.setViewportSize({ width: 1440, height: 900 })
    }
    await list.getByRole('button').click()
    await anchor.waitFor()
    if (name === 'owner' || name === 'merged') {
      for (const theme of ['light', 'dark']) {
        await page.evaluate(theme => { document.documentElement.dataset.theme = theme }, theme)
        await page.screenshot({ path: join(evidence, `${name}-${theme}.png`), animations: 'disabled' })
      }
    }
    console.log(`${name}: ${expected} · ${detail} (five surfaces)`)
  }
  assert.deepEqual(errors, [])
  assert.deepEqual(unexpectedWrites, [], 'Cancelling discard must not call a mutation endpoint')
  assert.equal(offOrigin, 0)
} finally {
  await browser.close()
}
