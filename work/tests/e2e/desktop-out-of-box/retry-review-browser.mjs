import assert from 'node:assert/strict'
import { mkdir } from 'node:fs/promises'
import { join } from 'node:path'
import { chromium } from 'playwright-core'

const [address, output] = process.argv.slice(2)
const origin = new URL(address).origin
assert(new URL(origin).hostname === '127.0.0.1' && output)
await mkdir(output, { recursive: true })
const browser = await chromium.launch({ executablePath: process.env.SOUS_TEST_CHROMIUM })
const at = 1_795_000_000_000
const bot = { id: 'lead', kind: 'lead', name: '项目负责人', project_id: 'project', profile_version: 1, perm_version: 1 }
const conversation = { id: 'main', kind: 'main', bot_id: 'lead', project_id: 'project', title: bot.name, archived: false,
  read_only: false, updated_at: at, last_message_seq: 1, unread_count: 0, needs_user_count: 0, running_count: 0 }
const candidate_oid = 'b'.repeat(40)
const approval_pin = { approval_version: 'e'.repeat(64), candidate_rev: 2, candidate_oid, candidate_tree_oid: 'c'.repeat(40), target_oid: 'd'.repeat(40) }
const anchor = { id: 'anchor', seq: 1, conversation_id: 'main', kind: 'delegate', from: 'bot:lead', body: '修复待办列表',
  to: ['user'], about: [{ type: 'task', id: 'task' }], copies: [], authority: 'data', attachments: [], refs: [], presentation: 'bubble', receipts: [], created_at: at }

try {
  for (const [size, width, height] of [['desktop', 1440, 900], ['phone', 390, 844]]) {
    for (const theme of ['light', 'dark']) {
      const context = await browser.newContext({ viewport: { width, height }, reducedMotion: 'reduce', serviceWorkers: 'block' })
      try {
        let seq = 10, phase = 'failed', generation = 12, requestCount = 0, finish, todoReads = 0
        const sockets = new Set(), unexpected = [], errors = []
        await context.addInitScript(t => localStorage.setItem('sous.theme', t), theme)
        await context.routeWebSocket('**/*', ws => {
          const url = new URL(ws.url())
          if (url.host !== new URL(origin).host) { unexpected.push(url.href); return ws.close() }
          if (url.pathname !== '/ws') { ws.connectToServer(); return }
          sockets.add(ws)
          ws.onClose(() => sockets.delete(ws))
        })
        await context.route('**/*', async route => {
          const url = new URL(route.request().url()), method = route.request().method()
          if (url.origin !== origin) { unexpected.push(url.href); return route.abort() }
          if (!url.pathname.startsWith('/api/v1/')) return route.continue()
          const path = url.pathname.slice('/api/v1'.length)
          if (path === '/auto-tasks/task/delivery-action' && method === 'POST') {
            requestCount++
            assert.deepEqual(route.request().postDataJSON(), { action: 'retry_review', candidate_rev: 2, candidate_oid, failure_generation: generation })
            return route.fulfill(await new Promise(resolve => { finish = resolve }))
          }
          if (method !== 'GET' && (method !== 'POST' || path !== '/conversations/main/read')) {
            unexpected.push(`${method} ${path}`)
            return route.abort()
          }
          const failed = phase === 'failed', approved = phase === 'approved'
          const todo = { id: failed ? 'review-failed' : 'review-approved', kind: 'blocked_change', title: failed ? '旧标题' : '审查已通过',
            bot_id: 'lead', source_id: 'task', conversation_id: 'main', created_at: at, action: { type: 'review_change', object_id: 'task' },
            merge_todo: { task_id: 'task', revision: 2, reason: failed ? 'review_failed' : 'needs_review', path_count: 1,
              ...(failed ? { candidate_rev: 2, candidate_oid, failure_generation: generation } : { approval: true, approval_pin, review_status: 'pending' }) } }
          const teamStatus = { state: 'done', phase: approved || failed ? 'delivery_blocked' : 'verifying', has_todo: failed || approved }
          const main = { ...conversation, needs_user_count: Number(failed || approved), task_states: [teamStatus] }
          const task = { id: 'task', project_id: 'project', title: '修复待办列表', state: 'done', updated_at: at + seq, changes: 1, merge: {
            state: failed || approved ? 'blocked' : 'reviewing', candidate_rev: 2, blocked_code: failed ? 'review_failed' : approved ? 'needs_review' : undefined,
            ...(approved ? { approval: approval_pin } : {}) } }
          const payload = {
            '/me': { logged_in: true, has_passkey: true, local_workspace: true }, '/capabilities': { supervisor: { state: 'ready' }, local_auto_work: true },
            '/overview': { projects: [], runs: [], nodes: [], schedules: [], tasks: [], approvals: [] }, '/conversations': { conversations: [main] },
            '/bots': { bots: [bot] }, '/conversations/main': { conversation: main, bot, children: [] },
            '/conversations/main/messages': { messages: [anchor], parts: [] }, '/conversations/main/read': { conversation_id: 'main', read_seq: 1, unread_count: 0 },
            '/bots/lead/team': { items: [{ ...teamStatus, id: 'task', task_id: 'task', helper_id: 'codex', title: task.title, updated_at: at }] },
            '/bots/lead/work-warnings': { warnings: [] }, '/quota-pools': { pools: [] },
            '/todos': { todos: failed || approved ? [todo] : [], counts: { blocked_change: Number(failed || approved) } },
            '/auto-tasks/task': task, '/tasks/task/auto-work': { work: null },
          }[path]
          if (path === '/todos') todoReads++
          return route.fulfill(payload ? { json: { ...payload, last_seq: seq } } : { status: 404, json: { code: 'not_found' } })
        })
        const page = await context.newPage()
        page.on('pageerror', error => errors.push(error.message))
        await page.goto(`${origin}/#/conversation=main`)
        const nav = page.locator(size === 'phone' ? '.tabbar' : '.bc-rail')
        await nav.getByRole('button', { name: '待办', exact: true }).click()
        const row = page.locator('[data-bot-row="review-failed"]')
        const shot = async (name) => {
          assert.equal(await page.locator('html').getAttribute('data-theme'), theme)
          assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth))
          await page.screenshot({ path: join(output, `${size}-${theme}-${name}.png`) })
        }
        const notify = (type, payload) => {
          assert(sockets.size > 0)
          for (const ws of sockets) ws.send(JSON.stringify({ seq: ++seq, type, ts: at + seq, actor: 'system', payload }))
        }
        await row.getByText('独立审查未通过', { exact: true }).waitFor()
        assert.equal(await row.getByRole('button', { name: /^(?:确认)?合并$/u }).count(), 0)
        await shot('failed')
        const button = row.getByRole('button', { name: '重新审查', exact: true })
        await button.evaluate(el => { el.click(); el.click() })
        const pending = row.getByRole('button', { name: '正在重新审查…', exact: true })
        await pending.waitFor()
        assert(await pending.isDisabled())
        assert.equal(await page.getByRole('dialog').count(), 0)
        await shot('pending')
        while (!finish) await new Promise(resolve => setTimeout(resolve, 10))
        const firstReads = todoReads
        finish({ status: 409, json: { error: { code: 'stale_version', message: '候选已更新' } } })
        await row.getByRole('alert').getByText('候选已更新', { exact: true }).waitFor()
        assert(await button.isDisabled())
        await new Promise((resolve, reject) => {
          const timeout = Date.now() + 5000
          const check = () => todoReads > firstReads ? resolve() : Date.now() >= timeout ? reject(new Error('409 did not refresh todos')) : setTimeout(check, 10)
          check()
        })
        await page.waitForFunction(() => document.querySelector('[data-bot-row="review-failed"]') !== null)
        finish = undefined
        generation++
        notify('bot.todo.changed', { bot_id: 'lead', conversation_id: 'main', todo_id: 'review-failed', kind: 'blocked_change', source_id: 'task', action: 'upsert' })
        await row.locator('button:enabled').getByText('重新审查', { exact: true }).waitFor()
        await row.getByRole('button', { name: '查看详情', exact: true }).click()
        const details = page.getByRole('dialog', { name: '修复待办列表' })
        await details.getByRole('button', { name: '重新审查', exact: true }).click()
        assert.equal(await details.getByRole('button', { name: /^(?:确认)?合并$/u }).count(), 0)
        await shot('details-pending')
        while (requestCount < 2) await new Promise(resolve => setTimeout(resolve, 10))
        finish({ status: 202, json: { seq: seq + 1 } })
        await details.getByRole('button', { name: '正在重新审查…', exact: true }).waitFor()
        assert(await details.getByRole('button', { name: '正在重新审查…', exact: true }).isDisabled())
        phase = 'waiting'
        notify('bot.todo.changed', { bot_id: 'lead', conversation_id: 'main', todo_id: 'review-failed', kind: 'blocked_change', source_id: 'task', action: 'remove' })
        notify('bot.team.changed', { bot_id: 'lead', task_id: 'task', reason: 'merge' })
        await details.getByRole('status').getByText('等待审查', { exact: true }).waitFor()
        await row.waitFor({ state: 'detached' })
        if (size === 'desktop') await page.locator('[data-task-card="task"] [data-tip="等待审查"]').getByText('进行中 · 等待审查', { exact: true }).waitFor()
        assert.equal(await details.getByRole('button', { name: /^(?:确认)?合并$/u }).count(), 0)
        phase = 'approved'
        notify('bot.todo.changed', { bot_id: 'lead', conversation_id: 'main', todo_id: 'review-approved', kind: 'blocked_change', source_id: 'task', action: 'upsert' })
        notify('bot.team.changed', { bot_id: 'lead', task_id: 'task', reason: 'merge' })
        assert.equal(await details.getByRole('button', { name: '确认合并', exact: true }).count(), 0)
        await page.keyboard.press('Escape')
        await details.waitFor({ state: 'detached' })
        await page.locator('[data-bot-row="review-approved"]').getByRole('button', { name: '确认合并', exact: true }).click()
        await details.getByRole('button', { name: '确认合并', exact: true }).waitFor()
        assert.equal(requestCount, 2)
        assert.deepEqual(unexpected, [])
        assert.deepEqual(errors, [])
        console.log(`${size}/${theme}: pinned retry, 409 refresh, 202 wait, fresh approval, no external request`)
      } finally { await context.close() }
    }
  }
} finally { await browser.close() }
