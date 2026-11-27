import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { once } from 'node:events'
import { mkdir, mkdtemp, rm } from 'node:fs/promises'
import { createServer } from 'node:net'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { chromium, type Browser, type WebSocketRoute } from 'playwright-core'

// Real loopback Hub and virtual Passkey; only staged Bot HTTP/WS projections are fixtures.
const root = resolve(import.meta.dir, '../../../..')
const home = await mkdtemp(join(tmpdir(), 'sous-p4-web-'))
const shots = process.env.SOUS_P4_SHOTS || join(root, 'work', 'logs', 'p4-web')
const web = process.env.SOUS_WEB_BUILD || join(root, 'build', 'web')
const binary = process.env.SOUS_CORE_BIN || join(root, 'build', 'core', process.platform === 'win32' ? 'sous.exe' : 'sous')
const listener = createServer()
listener.listen(0, '127.0.0.1')
await once(listener, 'listening')
const address = listener.address()
assert(address && typeof address === 'object')
const origin = `http://localhost:${address.port}`
await new Promise<void>((done) => listener.close(() => done()))
const hub = spawn(binary, ['hub', '--app-managed', '--agent', 'none', '--listen', `127.0.0.1:${address.port}`, '--public-url', origin, '--web-dir', web],
  { env: { ...process.env, SOUS_HOME: home }, stdio: ['pipe', 'pipe', 'pipe'] })
let browser: Browser | undefined
let startup = '', stderr = ''
hub.stdout.on('data', (data) => { startup += data.toString() })
hub.stderr.on('data', (data) => { stderr += data.toString() })
let spawnError: Error | undefined
hub.on('error', (error) => { spawnError = error })

const names: Record<string, string> = { sup: '主管', a: '官网', b: '设计系统' }
const now = Date.now(), start = now - 120_000
const bots = Object.entries(names).map(([id, name]) => ({ id, name, kind: id === 'sup' ? 'supervisor' : 'lead', project_id: id === 'sup' ? undefined : id, avatar: { kind: 'initial', value: name[0] }, profile_version: 1, perm_version: 1 }))
const conversations = bots.map(({ id, name, project_id }) => ({ id: `chat-${id}`, kind: 'main', bot_id: id, title: name, project_id, archived: false, read_only: false, updated_at: now, last_message_seq: 0, unread_count: 0, needs_user_count: 0, running_count: 0 }))
const pool = { id: 'model', label: '模型', source: 'provider', configured_limit: 2, effective_limit: 2, active_leases: 0, waiting_count: 0, state: 'normal', config_version: 1 }
const topic = '同步导航结构与更新后的设计规范，核对移动端超长文字的自动换行'.repeat(2)
const messages = [
  { sender: 'a', recipient: 'b', intent: 'tell', state: 'superseded', body: '第一版导航说明。', summary: '发送导航初稿' },
  { sender: 'b', recipient: 'a', intent: 'ask', state: 'expired', body: '移动端可以复用这套导航吗？', summary: '询问导航复用' },
  { sender: 'a', recipient: 'b', intent: 'tell', state: 'claimed', body: '不同尺寸已经核对。', summary: '核对不同尺寸' },
].map((message, i) => ({ ...message, id: `m${i}`, seq: 11 + i, collaboration_id: 'collab', created_at: start + i + 1 }))
const original = { id: 'ordinary-ask', seq: 16, conversation_id: 'chat-a', from: 'agent:helper', to: ['bot:a'], copies: [], kind: 'ask', body: '普通助手需要确认导航尺寸', authority: 'data', refs: [], about: [], receipts: [], attachments: [], presentation: 'bubble', urgent: false, wait: false, legacy: false, created_at: start + 10 }
Object.assign(conversations.find(({ id }) => id === 'chat-a')!, { last_message_seq: original.seq,
  last_message: { id: original.id, seq: original.seq, kind: original.kind, body_excerpt: original.body, at: original.created_at },
})
const cases = [{ name: 'desktop', width: 1440, height: 900 }, { name: 'phone', width: 390, height: 844 }]

try {
  for (let i = 0; i < 150 && !startup.includes('\n'); i++) {
    if (spawnError) throw spawnError
    if (hub.exitCode !== null) throw new Error(`Hub startup failed: ${stderr.replace(/#token=\S+/g, '#token=[redacted]')}`)
    await Bun.sleep(40)
  }
  assert(startup.includes('\n'), 'Hub did not return a startup record')
  const { setup_url: setup } = JSON.parse(startup.split('\n')[0])
  assert(setup, 'isolated Hub must issue a registration URL')
  browser = await chromium.launch({ executablePath: process.env.SOUS_TEST_CHROMIUM, headless: true })
  await mkdir(shots, { recursive: true })
  for (const screen of cases) for (const theme of ['light', 'dark'] as const) {
    // One account, fresh fixture state and a fresh page for each viewport/theme.
    const auth = resolve(home, 'browser-auth.json')
    const ctx = await browser.newContext({ viewport: { width: screen.width, height: screen.height }, isMobile: screen.name === 'phone',
      hasTouch: screen.name === 'phone', colorScheme: theme, reducedMotion: 'reduce', serviceWorkers: 'block', storageState: await Bun.file(auth).exists() ? auth : undefined })
    const external: string[] = []
    const collaborationWrites: string[] = []
    const requested = new Set<string>()
    let stage = 'lead', ended = false, paused = false, queue = 41, seq = 20
    const resumeAt = now + 20 * 60_000
    let socket: WebSocketRoute | undefined
    const sockets = new Set<WebSocketRoute>()
    const signal = (type: string, payload: object) => {
      assert(socket, 'workspace WS must be connected')
      const value = JSON.stringify({ seq: ++seq, id: `event-${seq}`, ts: Date.now(), type, actor: 'system', payload })
      for (const route of sockets) route.send(value)
    }
    await ctx.addInitScript((pref) => localStorage.setItem('sous.theme', pref), theme)
    await ctx.routeWebSocket(`${origin.replace('http:', 'ws:')}/ws?**`, (ws) => { socket = ws; sockets.add(ws); ws.onClose(() => sockets.delete(ws)) })
    await ctx.route('**/*', async (route) => {
      const request = route.request(), url = new URL(request.url())
      if (url.origin !== origin) { external.push(request.url()); return route.abort() }
      if (!url.pathname.startsWith('/api/v1/')) return route.continue()
      const path = url.pathname.slice('/api/v1/'.length)
      requested.add(`${path}${url.search}`)
      const json = (body: object) => route.fulfill({ json: body })
      const collaboration = { id: 'collab', participants: ['a', 'b'], topic, started_at: start, read_only: ended,
        ...(ended ? { ended_at: now, stop_reason: 'user_stopped' } : paused ? { paused_reason: 'hourly_quota', resume_at: resumeAt } : {}) }
      const historic = { id: 'legacy', participants: ['a', 'b'], topic: '旧会议', started_at: start - 1000, read_only: true, legacy_thread_id: 'old-meeting' }
      const single = { ...historic, id: 'single', participants: ['a'], topic: '导航评审', legacy_thread_id: 'single-meeting', ended_at: start, stop_reason: 'legacy_meeting' }
      const singleReadOnly = { ...historic, id: 'single-read-only', participants: ['a'], topic: single.topic, started_at: start - 86_400_000 }
      const longLegacy = { ...historic, id: 'long-legacy', participants: ['a'], topic: topic.repeat(3) }
      const unmatched = { ...historic, id: 'unmatched', participants: [], topic: '无匹配会议' }
      const ordinary = { id: original.id, conversation_id: 'chat-a', from: 'agent:helper', to: stage === 'user' ? 'user' : stage === 'lead' ? 'a' : 'sup',
        holder_layer: stage, deadline: stage === 'user' ? null : Date.now() + (stage === 'lead' ? 460_000 : 100_000), status: 'open', summary: original.body,
        created_at: original.created_at, updated_at: now, ...(stage === 'user' ? { user_message_id: 'user-ask' } : {}) }
      if (request.method() === 'POST' && (path.startsWith('bot/collaborations') || /^conversations\/[^/]+\/messages$/.test(path))) {
        collaborationWrites.push(path)
        if (path !== 'bot/collaborations/collab/stop' || request.postData() !== null) return route.fulfill({ status: 405 })
        ended = true
        return json({ collaboration: { ...collaboration, read_only: true, ended_at: now, stop_reason: 'user_stopped' } })
      }
      if (path === 'conversations') return json({ conversations, last_seq: 20 })
      if (path === 'bots') return json({ bots, last_seq: 20 })
      if (path === 'todos') return json({ last_seq: seq, counts: { ask: stage === 'user' ? 1 : 0 }, todos: stage === 'user' ? [{
        id: 'todo-ask', kind: 'ask', source_id: ordinary.id, bot_id: 'sup', conversation_id: 'chat-sup', message_id: 'user-ask', title: ordinary.summary, created_at: now, action: { type: 'reply', object_id: 'user-ask' },
      }] : [] })
      if (path === 'quota-pools') return json({ pools: [pool], last_seq: seq })
      if (path === 'bot/collaborations') return json({ items: [collaboration, historic, single, singleReadOnly, longLegacy, unmatched] })
      if (path === 'bot/collaborations/queue') return json({ total: url.searchParams.get('bot_id') === 'a' ? queue : 0, pending: [] })
      if (path === 'bot/collaborations/collab') return json({ collaboration, messages, events: [] })
      if (path === 'bot/collaborations/legacy') return json({ collaboration: historic, messages: [], events: [] })
      if (path === 'bot/collaborations/single') return json({ collaboration: single, messages: [], events: [] })
      if (path === 'bot/collaborations/collab/questions') return json({ items: [] })
      if (path === 'bot/questions') return json({ items: [ordinary] })
      if (path === 'threads/old-meeting/messages' || path === 'threads/single-meeting/messages') return json({ messages: [{ id: 'old-message', role: 'assistant', thread_id: path.split('/')[1], content: '保留旧会议原文。', seq: 1, created_at: start - 500 }], last_seq: seq })
      const chat = /^conversations\/(chat-[^/]+)(?:\/(\w+))?$/.exec(path)
      if (chat) {
        const chosen = conversations.find((row) => row.id === chat[1])
        if (chat[2] === 'messages') return json({ messages: chat[1] === 'chat-a' ? [original] : [], parts: [], last_seq: seq,
          question_events: chat[1] === 'chat-a' && stage !== 'lead' ? [{ question_id: ordinary.id, conversation_id: chat[1], from_layer: 'lead', to_layer: 'supervisor', waited_minutes: 10, at: now, automatic: true }] : [] })
        if (!chat[2]) return json({ conversation: chosen!, bot: bots.find((bot) => bot.id === chosen?.bot_id)!, children: [], last_seq: seq })
      }
      if (/^bots\/[^/]+\/team$/.test(path)) return json({ items: [], pools: [pool], max_parallel: 0, running_count: 0, last_seq: seq })
      if (/^bots\/[^/]+\/work-warnings$/.test(path)) return json({ warnings: [], last_seq: seq })
      return route.continue()
    })
    const page = await ctx.newPage()
    try {
      if (!(await Bun.file(auth).exists())) {
        const cdp = await ctx.newCDPSession(page)
        await cdp.send('WebAuthn.enable')
        await cdp.send('WebAuthn.addVirtualAuthenticator', { options: { protocol: 'ctap2', transport: 'internal', hasResidentKey: true, hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true } })
        await page.goto(setup)
        await page.getByRole('button', { name: '为本机工作区创建 Passkey' }).click()
      } else await page.goto(origin)
      const list = page.getByRole('complementary', { name: '会话列表' })
      const nav = (name: string) => page.locator(screen.name === 'phone' ? '.tabbar' : '.bc-rail').getByRole('button', { name, exact: true })
      const save = async (view: string) => {
        assert.equal(await page.locator('html').getAttribute('data-theme'), theme)
        assert(await page.evaluate(() => [...document.querySelectorAll<HTMLElement>('html, .bc-main, .bc-timeline, .bc-collab-entry, .bc-collab-event, .bc-crumbs')].every((el) => el.scrollWidth <= el.clientWidth + 1)), `horizontal overflow: ${view}`)
        await page.screenshot({ path: join(shots, `${screen.name}-${theme}-${view}.png`) })
      }
      await list.getByRole('button', { name: /官网/ }).waitFor()
      await ctx.storageState({ path: auth })
      assert.equal(await list.getByText(topic, { exact: true }).count(), 0)
      await list.getByRole('button', { name: /官网/ }).click()
      const active = page.getByRole('button', { name: /↔ 与 设计系统 协作/ })
      await active.waitFor()
      if (screen.name === 'phone') assert((await active.boundingBox())!.height > 24, 'the long collaboration entry should wrap on mobile')
      await save('entry')
      await active.click()
      const thread = page.getByRole('region', { name: '协作线程' })
      await thread.getByText('· 已被更新', { exact: true }).waitFor()
      await thread.getByText('· 已过期', { exact: true }).waitFor()
      const stop = thread.getByRole('button', { name: '叫停协作' })
      await stop.waitFor()
      assert.equal(await thread.locator('form').count(), 0)
      await save('thread')
      paused = true
      signal('bot.collaboration.changed', { collaboration_id: 'collab', bot_ids: ['a', 'b'], reason: 'hourly_quota' })
      await thread.getByText(/本小时自动轮数已用完，已暂停 · \d{2}:\d{2} 后继续/).waitFor()
      assert.equal(await thread.locator('.bc-collab-footer time').getAttribute('datetime'), new Date(resumeAt).toISOString())
      assert.equal(await thread.locator('form, .bc-collab-footer a').count(), 0)
      await save('paused-thread')
      await thread.getByRole('button', { name: '返回官网' }).click()
      await active.getByText('· 已暂停').waitFor()
      assert.equal(await active.getByRole('img', { name: '进行中' }).count(), 0)
      await save('paused-entry')
      await active.click()
      await thread.getByText(/本小时自动轮数已用完，已暂停/).waitFor()
      paused = false
      signal('bot.collaboration.changed', { collaboration_id: 'collab', bot_ids: ['a', 'b'], reason: 'resumed' })
      await thread.getByText(/本小时自动轮数已用完/).waitFor({ state: 'hidden' })
      await stop.click()
      const confirm = page.getByRole('dialog', { name: '叫停这条协作？' })
      await confirm.getByText('其他协作和已派出的任务不会停止。').waitFor()
      await confirm.getByRole('button', { name: '取消', exact: true }).click()
      await confirm.waitFor({ state: 'hidden' })
      assert.deepEqual(collaborationWrites, [])
      await stop.click()
      await confirm.getByRole('button', { name: '叫停', exact: true }).click()
      await thread.getByText(/协作已结束 · 已叫停/).waitFor()
      assert.equal(await stop.count(), 0)
      await save('ended')
      await thread.getByRole('button', { name: '返回官网' }).click()
      await page.getByRole('button', { name: /与 设计系统 的协作已结束 · 已结束/ }).click()
      await thread.getByText('旧会议', { exact: true }).waitFor()
      await thread.getByText('保留旧会议原文。').waitFor()
      assert.equal(await thread.locator('.bc-collab-footer time, form').count(), 0)
      await save('legacy')
      await thread.getByRole('button', { name: '返回官网' }).click()
      const singleMeeting = page.getByRole('button', { name: '↔ 旧会议：导航评审 · 已结束', exact: true })
      const readOnlyMeeting = page.getByRole('button', { name: '↔ 旧会议：导航评审 · 只读', exact: true })
      await readOnlyMeeting.waitFor()
      const endedTip = await singleMeeting.getAttribute('data-tip'), readOnlyTip = await readOnlyMeeting.getAttribute('data-tip')
      assert(endedTip?.includes(' – ') && readOnlyTip?.endsWith(' 起') && endedTip !== readOnlyTip)
      const longMeeting = page.getByRole('button', { name: `↔ 旧会议：${topic.repeat(3)} · 只读`, exact: true })
      assert(await longMeeting.evaluate((button) => {
        const [title, suffix] = [...button.children] as HTMLElement[]
        const a = title.getBoundingClientRect(), b = suffix.getBoundingClientRect(), box = button.getBoundingClientRect()
        return title.scrollWidth > title.clientWidth && getComputedStyle(title).textOverflow === 'ellipsis' &&
          b.top === a.top && b.right <= box.right && suffix.scrollWidth <= suffix.clientWidth && suffix.textContent?.endsWith('只读')
      }), 'long legacy title ellipsizes on a single line without clipping its suffix')
      if (screen.name === 'desktop') {
        await singleMeeting.hover()
        const tooltip = page.getByRole('tooltip').filter({ hasText: '导航评审' })
        await tooltip.waitFor()
        assert.equal(await tooltip.textContent(), endedTip)
        await readOnlyMeeting.hover()
        await tooltip.filter({ hasText: /起$/ }).waitFor()
        assert.equal(await tooltip.textContent(), readOnlyTip)
      }
      await save('legacy-entry')
      await singleMeeting.click()
      await thread.locator('.bc-crumbs').getByText('旧会议：导航评审', { exact: true }).waitFor()
      assert.equal(await thread.locator('.bc-crumbs').getByText('旧会议', { exact: true }).count(), 0)
      await save('legacy-single')
      await nav('消息').click()
      await list.getByRole('button', { name: /设计系统/ }).click()
      await page.getByRole('button', { name: '与 官网 的协作已结束 · 已结束' }).waitFor()
      assert.equal(await singleMeeting.count(), 0)
      assert.equal(await page.getByText('无匹配会议', { exact: false }).count(), 0)
      await nav('消息').click()
      await list.getByRole('button', { name: /主管/ }).click()
      const group = page.getByRole('button', { name: '官网 ↔ 设计系统 协作中 · 3 条往来' })
      await group.click()
      const row = page.getByRole('button', { name: '设计系统 → 官网：询问导航复用' })
      await row.waitFor()
      assert.equal(await page.getByText('第一版导航说明。').count(), 0)
      await save('summaries')
      await row.click()
      await thread.getByRole('button', { name: '返回主管' }).click()
      await row.and(page.locator(':focus')).waitFor()
      assert(page.url().endsWith('#/conversation=chat-sup'))
      await row.click()
      await thread.locator('.bc-crumbs').getByRole('button', { name: '设计系统', exact: true }).click()
      await page.getByRole('button', { name: '设计系统资料', exact: true }).waitFor()
      assert(page.url().endsWith('#/conversation=chat-b'))
      await nav('待办').click()
      const todos = page.getByRole('complementary', { name: '待办' })
      await todos.getByText('在负责人 · 剩 8 分钟').waitFor()
      stage = 'supervisor'
      signal('bot.collaboration.question.changed', { question_id: original.id, conversation_id: 'chat-a', reason: 'question_escalated' })
      await todos.locator('.bc-collab-warning').getByText('在主管 · 剩 2 分钟').waitFor()
      await save('todo')
      await todos.getByRole('button', { name: /普通助手需要确认导航尺寸/ }).click()
      await page.getByText('提问已转给主管（负责人 10 分钟未答）', { exact: true }).waitFor()
      assert.equal(await page.getByRole('button', { name: '回答', exact: true }).count(), 0)
      stage = 'user'
      signal('bot.collaboration.question.changed', { question_id: original.id, conversation_id: 'chat-a', reason: 'question_escalated' })
      signal('bot.todo.changed', { todo_id: 'todo-ask', action: 'upsert', kind: 'ask', conversation_id: 'chat-sup', message_id: 'user-ask' })
      await nav('待办').click()
      await todos.locator('[data-bot-row="todo-ask"]').waitFor()
      assert.equal(await todos.getByRole('button', { name: /普通助手需要确认导航尺寸/ }).count(), 1)
      assert.equal(await todos.getByText(/剩 .* 分钟/).count(), 0)
      await nav('消息').click()
      await list.getByRole('button', { name: /官网/ }).click()
      if (screen.name === 'phone') await page.getByRole('button', { name: '团队', exact: true }).click()
      const pending = page.getByText('待处理 · 官网', { exact: true })
      await pending.waitFor()
      await page.locator('.bc-collab-queue .bc-collab-warning').getByText('41/50', { exact: true }).waitFor()
      assert.equal(await page.locator('.bc-collab-queue meter').count(), 0)
      await save('queue')
      queue = 0
      signal('bot.collaboration.queue.changed', { collaboration_id: 'collab', bot_id: 'a', reason: 'claimed' })
      await pending.waitFor({ state: 'hidden' })
      for (const endpoint of ['bot/collaborations', 'bot/collaborations/collab', 'bot/collaborations/collab/questions', 'bot/collaborations/queue?bot_id=a', 'bot/questions?status=open']) assert(requested.has(endpoint), endpoint)
      assert.deepEqual(collaborationWrites, ['bot/collaborations/collab/stop'])
      assert.deepEqual(external, [])
      console.log(`P4 fixture flow OK: ${screen.name} ${theme}`)
    } catch (error) {
      console.error(`P4 fixture failed: ${screen.name} ${theme}; ${[...requested].join(', ')}`)
      console.error(await page.locator('main.bc-main').allTextContents())
      throw error
    } finally { await ctx.close() }
  }
} finally {
  await browser?.close()
  if (hub.pid && hub.exitCode === null && hub.signalCode === null) {
    const exit = once(hub, 'exit')
    const timeout = setTimeout(() => hub.kill('SIGKILL'), 5000)
    try { hub.stdin.end(); await exit } finally { clearTimeout(timeout) }
  }
  await rm(home, { recursive: true, force: true })
}
