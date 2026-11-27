import assert from 'node:assert/strict'
import { mkdir } from 'node:fs/promises'
import { join } from 'node:path'
import { chromium } from 'playwright-core'

const [address, evidence] = process.argv.slice(2)
const origin = new URL(address).origin
assert(new URL(origin).hostname === '127.0.0.1' && evidence, 'Provide a loopback Web server and an evidence directory')
await mkdir(evidence, { recursive: true })
const browser = await chromium.launch({ executablePath: process.env.SOUS_TEST_CHROMIUM, headless: true })
const created = 1_795_000_000_000
const bot = { id: 'lead', kind: 'lead', name: '项目负责人', project_id: 'project', profile_version: 1, perm_version: 1 }
const row = { id: 'main', kind: 'main', bot_id: 'lead', project_id: 'project', title: bot.name, archived: false,
  read_only: false, updated_at: created, last_message_seq: 3, unread_count: 0, needs_user_count: 0, running_count: 0 }
const message = { id: 'message', seq: 3, conversation_id: 'main', kind: 'chat', body: '请继续处理原消息。', about: [], from: 'user',
  to: ['bot:lead'], copies: [], authority: 'instruction', attachments: [], refs: [], urgent: false, wait: false, presentation: 'bubble',
  legacy: false, receipts: [{ recipient: 'bot:lead', state: 'delivered', delivered_at: created }], created_at: created }
const progress = { turn_no: 1, retryable: false, retry_attempt: 2 }
const exhausted = { turn_no: 1, retryable: true, retry_exhausted: true, cause: 'upstream_error', http_status: 502 }
const rejected = { turn_no: 2, retryable: false, cause: 'auth_failed', http_status: 401 }

try {
  for (const [size, width, height] of [['desktop', 1440, 900], ['phone', 390, 844]]) {
    for (const theme of ['light', 'dark']) {
      const context = await browser.newContext({ viewport: { width, height }, serviceWorkers: 'block', reducedMotion: 'reduce' })
      try {
        const sockets = new Set(), unexpected = [], errors = []
        let seq = 10, failure, clicks = 0, releaseClick
        await context.addInitScript(value => localStorage.setItem('sous.theme', value), theme)
        await context.routeWebSocket('**/*', ws => {
          const url = new URL(ws.url())
          if (url.host !== new URL(origin).host) { unexpected.push(url.href); return ws.close() }
          if (url.pathname !== '/ws') { ws.connectToServer(); return } // loopback Vite HMR, when running the dev build
          sockets.add(ws)
          ws.onClose(() => sockets.delete(ws))
        })
        await context.route('**/*', async route => {
          const url = new URL(route.request().url())
          if (url.origin !== origin) { unexpected.push(url.href); return route.abort() }
          if (!url.pathname.startsWith('/api/v1/')) return route.continue()
          const path = url.pathname.slice('/api/v1'.length), method = route.request().method()
          if (path === '/conversations/main/messages/message/retry' && method === 'POST') {
            clicks++
            assert.deepEqual(route.request().postDataJSON(), { turn_no: 1 })
            await new Promise(resolve => { releaseClick = resolve })
            return route.fulfill({ status: 202, json: {} })
          }
          if (method !== 'GET' && (method !== 'POST' || path !== '/conversations/main/read')) {
            unexpected.push(`${method} ${path}`)
            return route.abort()
          }
          const data = {
            '/me': { logged_in: true, has_passkey: true, local_workspace: true },
            '/capabilities': { supervisor: { state: 'ready' }, local_auto_work: true },
            '/overview': { projects: [], runs: [], nodes: [], schedules: [], tasks: [], approvals: [] },
            '/conversations': { conversations: [row] },
            '/bots': { bots: [bot] },
            '/conversations/main': { conversation: row, bot, children: [] },
            '/conversations/main/messages': { messages: [{ ...message, model_failure: failure }], parts: [] },
            '/conversations/main/read': { conversation_id: 'main', read_seq: 3, unread_count: 0 },
            '/bots/lead/team': { items: [] },
            '/bots/lead/work-warnings': { warnings: [] },
            '/quota-pools': { pools: [] },
            '/todos': { todos: [], counts: {} },
          }[path]
          return route.fulfill(data ? { json: { ...data, last_seq: seq } } : { status: 404, json: { code: 'not_found' } })
        })
        const page = await context.newPage()
        page.on('pageerror', error => errors.push(error.message))
        await page.goto(`${origin}/#/conversation=main`)
        const receipt = page.locator('[data-locate="message"] .bc-model-failure')
        const snapshot = async name => {
          assert.equal(await page.locator('html').getAttribute('data-theme'), theme)
          assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth))
          assert(await receipt.evaluate(el => el.scrollWidth <= el.clientWidth))
          assert.equal(await receipt.count(), 1)
          await page.screenshot({ path: join(evidence, `${size}-${theme}-${name}.png`) })
        }
        const turnEvent = (state, turn_no) => {
          assert(sockets.size > 0, 'expected the workbench WebSocket')
          const event = JSON.stringify({ seq: ++seq, type: 'bot.turn.state', ts: created + seq, actor: 'system',
            payload: { conversation_id: 'main', bot_id: 'lead', state, turn_no, reason_code: state === 'retrying' || state === 'blocked' ? 'model_failed' : undefined } })
          for (const ws of sockets) ws.send(event)
        }

        await page.locator('[data-locate="message"]').getByText('已送达', { exact: true }).waitFor()
        const thinking = page.getByLabel('正在思考', { exact: true })
        const waitForRetry = async () => {
          failure = progress
          turnEvent('retrying', 1)
          await receipt.getByText('模型暂时没响应，正在重试（2/3）', { exact: true }).waitFor()
          await thinking.waitFor({ state: 'detached' })
          assert.equal(await receipt.getByRole('button').count(), 0)
        }
        turnEvent('started', 1)
        await thinking.waitFor()
        await waitForRetry()
        await snapshot('retrying')
        failure = undefined
        turnEvent('resumed', 1)
        await thinking.waitFor()
        assert.equal(await receipt.count(), 0)
        await waitForRetry()
        failure = exhausted
        turnEvent('blocked', 1)
        await receipt.getByText('未回复 · 模型调用失败', { exact: true }).waitFor()
        await receipt.getByText('上游返回 502。', { exact: true }).waitFor()
        await snapshot('exhausted')
        const button = receipt.getByRole('button', { name: '重试', exact: true })
        await button.evaluate(el => { el.click(); el.click() })
        await receipt.getByRole('button', { name: '正在重试…', exact: true }).waitFor()
        assert(await receipt.getByRole('button', { name: '正在重试…', exact: true }).isDisabled())
        while (!releaseClick) await new Promise(resolve => setTimeout(resolve, 10))
        failure = undefined
        releaseClick()
        await receipt.waitFor({ state: 'detached' })
        assert.equal(clicks, 1)
        failure = rejected
        turnEvent('blocked', 2)
        await receipt.getByText('未回复 · 模型拒绝了请求', { exact: true }).waitFor()
        assert.equal(await receipt.getByRole('button').count(), 1)
        await snapshot('rejected')
        await receipt.getByRole('button', { name: '打开模型设置', exact: true }).click()
        await page.getByRole('dialog').waitFor()
        assert.equal(clicks, 1)
        assert.deepEqual(unexpected, [])
        assert.deepEqual(errors, [])
        console.log(`${size}/${theme}: three states, duplicate-click guard and settings passed; external requests: 0`)
      } finally { await context.close() }
    }
  }
} finally { await browser.close() }
