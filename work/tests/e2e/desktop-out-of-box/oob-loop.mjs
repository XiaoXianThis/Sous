import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { mkdir, mkdtemp, readdir, readFile, realpath, rm, stat, writeFile } from 'node:fs/promises'
import { createServer } from 'node:http'
import { request as httpsRequest } from 'node:https'
import { join, resolve } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { setTimeout as delay } from 'node:timers/promises'
import { installDesktopBridge } from './desktop-bridge.mjs'

const shellPath = execFileSync('getconf', ['PATH'], { encoding: 'utf8' }).trim()
const literal = value => `'${value.replaceAll("'", "''")}'`
const rows = (db, sql, env = { PATH: shellPath }) => JSON.parse(execFileSync('sqlite3', ['-readonly', '-json', db, sql],
  { env, encoding: 'utf8', stdio: ['ignore', 'pipe', 'inherit'] }) || '[]')

function findMergeReceipt(sqlite, leadId, taskId, afterSeq) {
  return sqlite(`SELECT b.id,b.message_seq
    FROM bot_messages b JOIN messages m ON m.id=b.id
    WHERE b.conversation_id=${literal(leadId)} AND b.sender='system' AND b.origin='system' AND b.kind='report'
      AND b.message_seq>${afterSeq} AND json_extract(b.flags,'$.presentation')='event'
      AND EXISTS (SELECT 1 FROM json_each(b.about) a
        WHERE json_extract(a.value,'$.type')='task' AND json_extract(a.value,'$.id')=${literal(taskId)})
      AND m.content LIKE '%的改动已合并到项目。' ORDER BY b.message_seq LIMIT 1`)[0]
}

function findHandoff(sqlite, leadId, requestId) {
  return sqlite(`SELECT b.id,b.message_seq,m.original_message_id
    FROM bot_messages b JOIN messages m ON m.id=b.id
    WHERE b.conversation_id=${literal(leadId)} AND b.sender='user' AND b.origin='user'
      AND b.handoff_by='sup' AND m.original_message_id=${literal(requestId)}`)[0]
}

function findLeadReply(sqlite, lead, handoff) {
  const recipient = literal(`bot:${lead.bot_id}`)
  return sqlite(`SELECT i.state AS delivery_state,i.processed_at,
    answer.id AS reply_id,answer.conversation_id AS reply_conversation
    FROM bot_inbox i JOIN messages replied ON replied.bot_reply_id=i.message_id
    JOIN bot_messages answer ON answer.id=replied.id
    WHERE i.message_id=${literal(handoff.id)} AND i.recipient=${recipient} AND i.copy=0 AND i.processed_at>0
      AND answer.conversation_id=${literal(lead.id)} AND answer.sender=${recipient} AND answer.origin='bot'
      AND answer.kind='chat' AND answer.message_seq>${handoff.message_seq} ORDER BY answer.message_seq LIMIT 1`)[0]
}

async function checkDB(stateDir) {
  const path = resolve(stateDir, 'sous', 'workspace', 'hub.db')
  assert((await stat(path)).isFile(), 'Expected the isolated state/sous/workspace/hub.db')
  const db = pathToFileURL(path)
  db.search = 'mode=ro&immutable=1'
  const sqlite = sql => rows(db.href, sql)
  const merge = sqlite(`SELECT c.id AS lead_id,a.id AS task_id,a.first_seq FROM bot_merge_entries m
    JOIN auto_work a ON a.id=m.task_id JOIN conversations c ON c.bot_id=a.bot_id AND c.kind='main'
    WHERE m.state='merged' ORDER BY m.ready_seq DESC,m.candidate_rev DESC LIMIT 1`)[0]
  const request = sqlite(`SELECT b.id FROM bot_messages b JOIN conversations c ON c.id=b.conversation_id
    WHERE c.bot_id='sup' AND c.kind='main' AND b.sender='user' AND b.origin='user' AND b.handoff_by IS NULL
    ORDER BY b.message_seq DESC LIMIT 1`)[0]
  const leads = sqlite(`SELECT c.id,c.bot_id FROM conversations c JOIN bots b ON b.id=c.bot_id
    WHERE c.kind='main' AND b.kind='lead'`)
  assert(leads.length, 'Expected at least one project lead in this fixture')
  // Exercise all SQL even when this fixture has no merge or no handoff copy.
  const receipt = findMergeReceipt(sqlite, merge?.lead_id ?? leads[0].id, merge?.task_id ?? '', merge?.first_seq ?? 0)
  const handoffs = leads.flatMap(lead => {
    const handoff = findHandoff(sqlite, lead.id, request?.id ?? '')
    return handoff ? [{ lead, handoff }] : []
  })
  assert(handoffs.length <= 1, 'Expected the latest supervisor request to target at most one lead in this fixture')
  const { lead, handoff } = handoffs[0] ?? { lead: leads[0] }
  const reply = findLeadReply(sqlite, lead, handoff ?? { id: '', message_seq: 0 })
  console.log(JSON.stringify({ merge_receipt: receipt ?? (merge ? '缺失' : '无合并任务'),
    handoff: handoff ?? (request ? '负责人没有收到原话副本' : '无主管请求'),
    lead_reply: reply ?? (handoff ? '缺少已处理的关联回复' : '无原话副本'),
  }, null, 2))
  if ((merge && !receipt) || (request && !reply)) process.exitCode = 1
}

const args = process.argv.slice(2)
if (args.length === 2 && args[0] === '--check-db') {
  await checkDB(args[1])
  process.exit(process.exitCode ?? 0)
}
assert(args.length === 1 && ['--dry', '--live', '--full'].includes(args[0]), 'Usage: node oob-loop.mjs --dry | --live | --full | --check-db <state-dir>')
const dry = args[0] === '--dry', full = args[0] === '--full'
const root = new URL('../../../../', import.meta.url)
const bundle = fileURLToPath(new URL('build/desktop-e2e/sous.app/', root))
const runs = fileURLToPath(new URL('work/tmp/desktop-out-of-box/runs/', root))
const { chromium } = await import('playwright-core')
await mkdir(runs, { recursive: true, mode: 0o700 })
const run = await mkdtemp(join(runs, dry ? 'dry-' : 'live-'))
const evidence = join(run, 'evidence'), state = join(run, 'state')
const home = join(state, 'sous'), project = join(state, 'test-project')
const env = { PATH: shellPath, HOME: join(state, 'user'), TMPDIR: join(state, 'tmp'),
  SOUS_HOME: home, SOUS_LOG_DIR: join(state, 'logs'), SOUS_E2E_PROJECT: project }
const db = join(home, 'workspace', 'hub.db')
const sqlite = sql => rows(db, sql, env)
const git = (...argv) => execFileSync('git', ['-C', project, ...argv], { env, encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] })
const version = execFileSync('plutil', ['-extract', 'CFBundleShortVersionString', 'raw', '-o', '-', join(bundle, 'Contents/Info.plist')], { env: { PATH: shellPath }, encoding: 'utf8' }).trim()
assert.equal(version, 'dev', 'Expected the dev E2E bundle')

let browser, context, page, app, exited, origin, stage = 'setup', externalBlocked = 0
const report = { mode: args[0].slice(2), steps: {} }

async function poll(label, read, timeout = 20000) {
  const deadline = Date.now() + timeout
  do {
    const value = await read()
    if (value) return value
    await delay(200)
  } while (Date.now() < deadline)
  throw new Error(`${label}: timeout`)
}

async function start() {
  context = await browser.newContext({ viewport: { width: 1180, height: 780 }, serviceWorkers: 'block' })
  app = spawn(join(bundle, 'Contents/MacOS/sous-desktop'), ['--e2e'], { env, cwd: state, stdio: 'ignore' })
  exited = new Promise(resolve => {
    app.once('error', () => resolve({ code: -1 }))
    app.once('exit', (code, signal) => resolve({ code, signal }))
  })
  await poll('desktop login handoff', async () => {
    if (!app.pid || app.exitCode !== null || app.signalCode !== null) throw new Error('Desktop exited before login')
    return stat(join(home, 'e2e-login.json')).then(s => s.isFile(), e => { if (e.code !== 'ENOENT') throw e })
  }, 32000)
  const url = await installDesktopBridge(context, home)
  origin = new URL(url).origin
  await context.route('**/*', route => {
    if (new URL(route.request().url()).origin === origin) return route.continue()
    externalBlocked++
    return route.abort()
  })
  page = await context.newPage()
  page.setDefaultTimeout(12000)
  const [login, entry] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === '/api/v1/auth/desktop' && r.request().method() === 'POST', { timeout: 12000 }),
    page.goto(url),
  ])
  assert.equal(entry.status(), 200)
  assert.equal(login.status(), 200)
}

async function stop() {
  try { await context?.close() } finally {
    if (app?.pid && app.exitCode === null && app.signalCode === null) app.kill('SIGTERM')
    if (exited) assert(await Promise.race([exited, delay(50000, null, { ref: false })]), 'Desktop did not stop; state retained')
  }
  if (origin) await poll('isolated Hub shutdown', async () => {
    try { await fetch(`${origin}/api/v1/me`, { signal: AbortSignal.timeout(500) }); return false }
    catch (error) { return error.cause?.code === 'ECONNREFUSED' }
  }, 6000)
  context = page = app = exited = origin = undefined
}

// Never record Playwright traces, raw provider responses, or credential fields.
async function shot(name) {
  await page.screenshot({ path: join(evidence, `${name}.png`),
    mask: [page.locator('input[type="password"], input[type="url"]'), page.getByRole('alert')], timeout: 8000 })
}

async function collectDiagnostics() {
  const root = join(home, 'agent-runs')
  const dirs = await readdir(root, { withFileTypes: true }).catch(error => {
    if (error.code === 'ENOENT') return []
    throw error
  })
  const files = []
  for (const dir of dirs.filter(entry => entry.isDirectory())) {
    const path = join(root, dir.name, 'diagnostics.log')
    const text = await readFile(path, 'utf8').catch(error => {
      if (error.code === 'ENOENT') return null
      throw error
    })
    if (text !== null) files.push({ path, lines: text.split(/\r?\n/).filter(line => line.trim()).length })
  }
  return { directory: root, files, total_lines: files.reduce((sum, file) => sum + file.lines, 0) }
}

async function openProject() {
  const nav = page.getByRole('button', { name: '新建项目', exact: true })
  const skip = page.getByRole('button', { name: '稍后再选，先看看', exact: true })
  if (dry) {
    await nav.or(skip).first().waitFor()
    if (await skip.isVisible()) await skip.click()
  }
  await nav.click()
  const [created] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === '/api/v1/projects' && r.request().method() === 'POST', { timeout: 12000 }),
    page.getByRole('button', { name: '选择本机文件夹', exact: true }).click(),
  ])
  assert(created.ok(), `Project registration returned ${created.status()}`)
  const directory = await realpath(project)
  const binding = await poll('project binding', () => sqlite(`SELECT project_id FROM auto_work_grants WHERE directory = ${literal(directory)}`)[0])
  report.steps.project = { project_id: binding.project_id, bound: true }
  const list = await context.request.get(`${origin}/api/v1/conversations`, { maxRedirects: 0, timeout: 5000 })
  report.steps.bot_api = { conversations_status: list.status() }
  assert(list.ok(), `Project bound; GET /api/v1/conversations returned ${list.status()} in the bundled Hub`)
  const lead = await poll('project lead projection', () => sqlite(`SELECT c.id, b.id AS bot_id FROM conversations c
    JOIN bots b ON b.id=c.bot_id WHERE c.kind='main' AND b.kind='lead' AND b.project_id=${literal(binding.project_id)}`)[0])
  const title = page.getByRole('button', { name: 'test-project资料', exact: true })
  await title.filter({ hasText: '负责人' }).waitFor()
  await page.getByRole('textbox', { name: '发消息', exact: true }).waitFor()
  if (dry) {
    await page.getByRole('button', { name: '选模型', exact: true }).waitFor()
    report.steps.model_entry_visible = true
  }
  report.steps.lead = lead
  await shot('02-project-lead')
  return { ...lead, project_id: binding.project_id }
}

// Explicit live opt-in only. The loopback meter streams to one fixed HTTPS
// endpoint, never follows redirects, and keeps credentials outside the app.
let modelMeter
async function startModelMeter() {
  const base = new URL(process.env.OOB_MODEL_BASE_URL ?? '')
  const model = process.env.OOB_MODEL_ID
  const key = process.env.OOB_MODEL_KEY
  const limit = Number(process.env.OOB_MODEL_HTTP_LIMIT ?? 80)
  assert(base.protocol === 'https:' && !base.username && !base.password && !base.search && !base.hash)
  assert(model && key && Number.isSafeInteger(limit) && limit > 0 && limit <= 200)
  const prefix = `/${randomUUID()}`
  const counts = { total: 0, responses: 0, models: 0, rejected_at_limit: 0, limit }
  report.model_http = counts
  const server = createServer((req, res) => {
    const route = req.url === `${prefix}/responses` && req.method === 'POST' ? 'responses'
      : req.url === `${prefix}/models` && req.method === 'GET' ? 'models' : ''
    if (!route) { res.writeHead(404).end(); return }
    if (counts.total >= limit) { counts.rejected_at_limit++; res.writeHead(429).end(); return }
    const target = new URL(base)
    target.pathname = `${base.pathname.replace(/\/+$/, '')}/${route}`
    const headers = { authorization: `Bearer ${key}`, accept: req.headers.accept ?? '*/*' }
    for (const name of ['content-type', 'content-length']) {
      if (req.headers[name]) headers[name] = req.headers[name]
    }
    const up = httpsRequest(target, { method: req.method, headers }, response => {
      if (response.statusCode >= 300 && response.statusCode < 400) {
        response.resume()
        res.writeHead(502).end()
        return
      }
      response.on('error', () => res.destroy())
      res.writeHead(response.statusCode, {
        'content-type': response.headers['content-type'] ?? 'application/octet-stream',
        ...(response.headers['retry-after'] ? { 'retry-after': response.headers['retry-after'] } : {}),
      })
      response.pipe(res)
    })
    counts.total++
    counts[route]++
    up.setTimeout(120000, () => up.destroy())
    up.on('error', () => { if (res.headersSent) res.destroy(); else res.writeHead(502).end() })
    req.on('error', () => up.destroy())
    res.on('close', () => up.destroy())
    req.pipe(up)
  })
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(0, '127.0.0.1', resolve) })
  modelMeter = server
  return { model, url: `http://127.0.0.1:${server.address().port}${prefix}` }
}

const liveWait = 240000
const rowBy = (key, id) => page.locator(`[data-${key}=${JSON.stringify(id)}]`)
const navTab = name => page.getByRole('button', { name, exact: true })

async function openConversation(id) {
  await navTab('消息').click()
  await rowBy('bot-row', id).getByRole('button').click()
}

async function sendChat(id, body) {
  const input = page.getByRole('textbox', { name: '发消息', exact: true })
  await input.fill(body)
  const [response] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === `/api/v1/conversations/${id}/messages` && r.request().method() === 'POST'),
    input.press('Enter'),
  ])
  assert.equal(response.status(), 202)
  const { message_id: messageId } = await response.json()
  return poll('persisted sent message', () => sqlite(`SELECT id,message_seq FROM bot_messages
    WHERE id=${literal(messageId)} AND conversation_id=${literal(id)} AND origin='user'`)[0])
}

async function liveLoop() {
  await configureModel()
  stage = '2. bind project and enter lead conversation'
  const lead = await openProject()
  const initialHead = git('rev-parse', 'HEAD').trim()
  stage = '3. send change request to project lead'
  const request = await sendChat(lead.id, '在项目根目录创建 hello.txt，内容是 hello')
  report.steps.change_request = request
  await rowBy('locate', request.id).waitFor()
  await shot('03-change-request')
  await liveRest(lead, request, initialHead)
}

async function configureModel() {
  stage = '1. configure model through welcome'
  const model = await startModelMeter()
  await page.getByRole('button', { name: /^自定义/ }).click()
  const form = page.getByRole('form', { name: '选择模型' })
  await form.getByLabel('接口类型').selectOption('openai-responses')
  await form.getByLabel('地址').fill(model.url)
  const modelField = form.getByLabel('模型', { exact: true })
  const fieldsReady = await modelField.evaluate(el => el.tagName === 'SELECT')
  if (fieldsReady) await modelField.selectOption(model.model)
  else await modelField.fill(model.model)
  const [saved] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === '/api/v1/supervisor/model' && r.request().method() === 'PUT', { timeout: 120000 }),
    form.getByRole('button', { name: '开始', exact: true }).click(),
  ])
  report.steps.model = { status: saved.status() }
  assert(saved.ok())
  await page.getByRole('button', { name: '新建项目', exact: true }).waitFor()
  await shot('01-model-configured')
}

async function liveRest(lead, request, initialHead) {
  stage = '4. observe actual Codex sub-agent and team status'
  const task = await poll('Codex task and child session', () => sqlite(`SELECT a.id AS task_id,a.state,a.helper,
    s.id AS agent_id,s.conversation_id,json_extract(s.record,'$.State') AS session_state
    FROM auto_work a JOIN bot_agent_sessions s ON s.task_id=a.id
    WHERE a.bot_id=${literal(lead.bot_id)} AND a.project_id=${literal(lead.project_id)} AND a.helper='codex'
      AND a.first_seq>=${request.message_seq} ORDER BY a.created_at,a.id LIMIT 1`)[0], liveWait)
  report.steps.agent = task
  const team = page.getByRole('complementary', { name: '团队' })
  if (!(await team.isVisible())) await navTab('团队栏').click()
  const slot = team.locator('.bc-slot.bc-card').filter({ hasText: /Codex/i })
  await slot.locator('small').filter({ hasText: /\S/ }).waitFor()
  report.steps.agent.team_status = (await slot.locator('small').innerText()).trim()
  await shot('04-team-agent')

  stage = '5a. wait for manual merge approval'
  const pendingMerge = () => sqlite(`SELECT t.id,t.message_id,m.candidate_rev,m.state,a.state AS task_state
    FROM bot_todos t JOIN bot_merge_entries m ON m.task_id=t.source_id JOIN auto_work a ON a.id=m.task_id
    WHERE t.kind='blocked_change' AND t.closed_at=0 AND m.task_id=${literal(task.task_id)}
      AND m.state='blocked' AND json_extract(m.record,'$.BlockedCode')='review_required' ORDER BY m.candidate_rev DESC LIMIT 1`)[0]
  const approval = await poll('merge queue and approval todo', () => {
    const pending = pendingMerge()
    if (pending) return pending
    const current = sqlite(`SELECT state,reason FROM auto_work WHERE id=${literal(task.task_id)}`)[0]
    if (['blocked', 'failed', 'cancelled', 'dropped'].includes(current?.state)) {
      throw new Error('Codex task stopped before merge approval')
    }
  }, liveWait)
  report.steps.pending_merge = approval
  await navTab('待办').click()
  await rowBy('bot-row', approval.id).waitFor()
  await shot('05a-merge-todo')

  stage = '7a. restart with merge approval still pending'
  await stop()
  await start()
  const restored = await poll('same pending approval after restart', pendingMerge)
  assert.deepEqual(restored, approval)
  assert.equal(git('rev-parse', 'HEAD').trim(), initialHead)
  await navTab('待办').click()
  await rowBy('bot-row', approval.id).waitFor()
  report.steps.pending_after_restart = restored
  await shot('07a-restored-pending-merge')

  stage = '5b. approve exact merge candidate and verify Git'
  await rowBy('bot-row', approval.id).click()
  await rowBy('locate', approval.message_id).getByRole('button', { name: '详情', exact: true }).click()
  const approve = page.getByRole('dialog').getByRole('button', { name: '合并', exact: true })
  await approve.waitFor()
  await shot('05b-review-candidate')
  const [accepted] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === `/api/v1/auto-tasks/${task.task_id}/merge` && r.request().method() === 'POST'),
    approve.click(),
  ])
  report.steps.approval_http_status = accepted.status()
  assert(accepted.ok())
  const { approval_id: approvalId } = await accepted.json()
  const merged = await poll('manual approval consumed and merge persisted', () => sqlite(`SELECT m.task_id,m.candidate_rev,m.state,p.id AS approval_id,p.approval_seq
    FROM bot_merge_entries m JOIN bot_merge_approvals p ON p.task_id=m.task_id AND p.candidate_rev=m.candidate_rev
    WHERE m.task_id=${literal(task.task_id)} AND m.candidate_rev=${approval.candidate_rev}
      AND m.state='merged' AND p.id=${literal(approvalId)} AND p.consumed_by<>''`)[0], liveWait)
  const content = await readFile(join(project, 'hello.txt'), 'utf8')
  const fileCommit = git('log', '-1', '--format=%H', '--', 'hello.txt').trim()
  report.steps.merge = { ...merged, file_commit: fileCommit, content, exact_content: content === 'hello',
    git_log: git('log', '-2', '--format=%h %s').trimEnd().split('\n') }
  assert.equal(content, 'hello')
  assert(fileCommit && fileCommit !== initialHead)
  assert.equal(git('show', 'HEAD:hello.txt'), 'hello')
  stage = '5c. verify persisted merge success receipt in lead conversation'
  const mergeReceipt = await poll('merge success receipt', () => findMergeReceipt(sqlite, lead.id, task.task_id, request.message_seq))
  report.steps.merge_receipt = mergeReceipt
  await page.keyboard.press('Escape')
  await openConversation(lead.id)
  await rowBy('locate', mergeReceipt.id).waitFor()
  await shot('05c-merged')

  stage = '6. supervisor sends to lead and lead replies'
  const supervisor = sqlite("SELECT id FROM conversations WHERE bot_id='sup' AND kind='main'")[0]
  assert(supervisor)
  await openConversation(supervisor.id)
  const coordination = await sendChat(supervisor.id, '请把这句话转给 test-project 的负责人：请回复确认 hello.txt 已合并。不需要修改文件。')
  report.steps.supervisor_request = coordination
  await rowBy('locate', coordination.id).waitFor()
  await shot('06a-supervisor-request')
  stage = '6a. verify supervisor handoff copy in lead conversation'
  const handoff = await poll('supervisor handoff copy', () => findHandoff(sqlite, lead.id, coordination.id), liveWait)
  report.steps.handoff = handoff
  await openConversation(lead.id)
  await rowBy('locate', handoff.id).waitFor()
  await shot('06b-handoff-copy')

  stage = '6b. verify lead processed the handoff copy and replied to it'
  const reply = await poll('processed handoff and durable linked lead reply', () => findLeadReply(sqlite, lead, handoff), liveWait)
  report.steps.lead_reply = reply
  await openConversation(reply.reply_conversation)
  await rowBy('locate', reply.reply_id).waitFor()
  await shot('06c-lead-reply')

  stage = '7b. restart and verify merged result and reply remain'
  const finalHead = git('rev-parse', 'HEAD').trim()
  await stop()
  await start()
  assert.equal(git('rev-parse', 'HEAD').trim(), finalHead)
  assert.equal(git('show', 'HEAD:hello.txt'), 'hello')
  assert.equal(sqlite(`SELECT state FROM bot_merge_entries WHERE task_id=${literal(task.task_id)} AND candidate_rev=${approval.candidate_rev}`)[0]?.state, 'merged')
  assert.equal(sqlite(`SELECT conversation_id FROM bot_messages WHERE id=${literal(reply.reply_id)}`)[0]?.conversation_id, reply.reply_conversation)
  await openConversation(reply.reply_conversation)
  await rowBy('locate', reply.reply_id).waitFor()
  report.steps.recovered = { head: finalHead, task_id: task.task_id, reply_id: reply.reply_id }
  await shot('07b-restarted')
}

// --full: the 12-step out-of-box acceptance flow on a dev branch.
const codexTask = (lead, afterSeq, exclude = []) => sqlite(`SELECT a.id AS task_id,a.state,a.helper,a.first_seq,
    s.id AS agent_id,s.conversation_id,json_extract(s.record,'$.State') AS session_state
    FROM auto_work a JOIN bot_agent_sessions s ON s.task_id=a.id
    WHERE a.bot_id=${literal(lead.bot_id)} AND a.project_id=${literal(lead.project_id)} AND a.helper='codex'
      AND a.first_seq>=${afterSeq} ${exclude.map(id => `AND a.id<>${literal(id)}`).join(' ')}
    ORDER BY a.created_at,a.id LIMIT 1`)[0]
const liveLeases = taskId => sqlite(`SELECT count(*) AS n FROM bot_work_leases WHERE task_id=${literal(taskId)} AND state<>'released'`)[0].n
const taskState = taskId => sqlite(`SELECT state,reason FROM auto_work WHERE id=${literal(taskId)}`)[0]

async function waitPendingMerge(task) {
  const pending = () => sqlite(`SELECT t.id,t.message_id,m.candidate_rev,m.state,a.state AS task_state
    FROM bot_todos t JOIN bot_merge_entries m ON m.task_id=t.source_id JOIN auto_work a ON a.id=m.task_id
    WHERE t.kind='blocked_change' AND t.closed_at=0 AND m.task_id=${literal(task.task_id)}
      AND m.state='blocked' AND json_extract(m.record,'$.BlockedCode')='review_required' ORDER BY m.candidate_rev DESC LIMIT 1`)[0]
  return poll(`pending review for ${task.task_id}`, () => {
    const found = pending()
    if (found) return found
    if (['blocked', 'failed', 'cancelled', 'dropped'].includes(taskState(task.task_id)?.state)) throw new Error('Codex task stopped before review')
  }, liveWait)
}

async function watchScrims() {
  await page.evaluate(() => {
    const count = () => document.querySelectorAll('.bc-scrim').length
    window.maxScrims = count()
    new MutationObserver(() => { window.maxScrims = Math.max(window.maxScrims, count()) })
      .observe(document.body, { subtree: true, childList: true })
  })
}

async function settledReceiptStates(messages) {
  const states = []
  for (const message of messages) {
    const receipt = rowBy('locate', message.id).locator('[data-receipt-state]').first()
    await rowBy('locate', message.id).locator('[data-receipt-state="read"], [data-receipt-state="undelivered"]').first().waitFor()
    const state = await receipt.getAttribute('data-receipt-state')
    assert(['read', 'undelivered'].includes(state))
    if (state === 'undelivered') assert.match(await receipt.innerText(), /已叫停 · 未送达/)
    states.push(state)
  }
  return states
}

async function setAppearance(theme) {
  await navTab('设置').click()
  await page.getByRole('navigation', { name: '设置分类' }).getByRole('button', { name: '通用', exact: true }).click()
  await page.getByRole('radio', { name: theme === 'light' ? '浅色' : '深色', exact: true }).click()
  await page.locator(`html[data-theme="${theme}"]`).waitFor({ state: 'attached' })
  await navTab('关闭设置').click()
  await page.getByRole('dialog').waitFor({ state: 'hidden' })
  const colors = await page.locator('.bc-chat').evaluate(chat => {
    const token = document.createElement('span')
    token.style.backgroundColor = 'var(--bg)'
    chat.append(token)
    const wanted = getComputedStyle(token).backgroundColor
    token.remove()
    return { wanted, actual: getComputedStyle(chat).backgroundColor }
  })
  assert.equal(colors.actual, colors.wanted)
  return colors.actual
}

async function approveMerge(task, approval, name) {
  await navTab('待办').click()
  await rowBy('bot-row', approval.id).click()
  await watchScrims()
  await rowBy('locate', approval.message_id).getByRole('button', { name: '详情', exact: true }).click()
  const modal = page.locator('[role=dialog][data-state=open]')
  await modal.getByRole('button', { name: '审查', exact: true }).click()
  const approve = modal.getByRole('button', { name: '合并', exact: true })
  await approve.waitFor()
  assert.equal(await modal.evaluate(el => getComputedStyle(el).opacity), '1')
  assert.equal(await page.locator('.bc-scrim').count(), 1)
  assert.equal(await page.evaluate(() => window.maxScrims), 1)
  assert.doesNotMatch(await modal.innerText(), /Model metadata for sous not found|(?:^|\n)(?:Warning|Error):/m)
  await shot(`${name}-review`)
  const [accepted] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === `/api/v1/auto-tasks/${task.task_id}/merge` && r.request().method() === 'POST'),
    approve.click(),
  ])
  assert(accepted.ok(), `merge approval returned ${accepted.status()}`)
  const { approval_id: approvalId } = await accepted.json()
  assert(approvalId, 'merge response did not identify an approval')
  if (name === 's06') {
    report.steps.s06_approval = { task_id: task.task_id, candidate_rev: approval.candidate_rev,
      http_status: accepted.status(), approval_id: approvalId }
  }
  const merged = await poll('approval consumed and merge persisted', () => sqlite(`SELECT m.task_id,m.candidate_rev,m.state,json_extract(m.record,'$.BranchRef') AS branch_ref
    FROM bot_merge_entries m JOIN bot_merge_approvals p ON p.task_id=m.task_id AND p.candidate_rev=m.candidate_rev
    WHERE m.task_id=${literal(task.task_id)} AND m.candidate_rev=${approval.candidate_rev}
      AND m.state='merged' AND p.id=${literal(approvalId)} AND p.consumed_by<>''`)[0], liveWait)
  await page.keyboard.press('Escape')
  await modal.waitFor({ state: 'detached' })
  await page.locator('.bc-scrim').waitFor({ state: 'detached' })
  assert.equal(await page.evaluate(() => window.maxScrims), 1)
  return merged
}

async function fullLoop() {
  await configureModel()
  const lead = await openProject()
  const supervisor = sqlite("SELECT id FROM conversations WHERE bot_id='sup' AND kind='main'")[0]
  assert(supervisor)
  const steps = report.steps

  stage = '1. supervisor hands the request to the lead'
  await openConversation(supervisor.id)
  const ask = await sendChat(supervisor.id, '请让 test-project 的负责人在项目根目录创建 hello.txt，内容是 hello。')
  const handoff = await poll('supervisor handoff copy', () => findHandoff(sqlite, lead.id, ask.id), liveWait)
  steps.s01_handoff = handoff
  await openConversation(lead.id)
  await rowBy('locate', handoff.id).waitFor()
  await shot('s01-handoff')

  stage = '2. dispatch from dev'
  const devHead = git('rev-parse', 'dev').trim()
  const first = await poll('first Codex task', () => codexTask(lead, handoff.message_seq), liveWait)
  steps.s02_dispatch = { ...first, checked_out: git('rev-parse', '--abbrev-ref', 'HEAD').trim(), dev_head: devHead }
  assert.equal(steps.s02_dispatch.checked_out, 'dev')

  stage = '3-5. wait for implementation, verification and pending review'
  const approval = await waitPendingMerge(first)
  stage = '3. check the implemented candidate before approval'
  const candidate = sqlite(`SELECT json_extract(m.record,'$.CandidateOID') AS candidate_oid,
      json_extract(a.result,'$.changes') AS changes,
      CASE WHEN trim(a.verify)<>'' THEN json_extract(a.result,'$.verify_exit') END AS verify_exit
    FROM bot_merge_entries m JOIN auto_work a ON a.id=m.task_id
    WHERE m.task_id=${literal(first.task_id)} AND m.candidate_rev=${approval.candidate_rev}`)[0]
  assert(candidate?.changes > 0, 'Codex did not produce any changes')
  assert.match(candidate.candidate_oid, /^[0-9a-f]{40}$/)
  assert.notEqual(candidate.candidate_oid, devHead)
  const candidateContent = git('show', `${candidate.candidate_oid}:hello.txt`)
  assert.equal(candidateContent, 'hello')
  steps.s03_implementation = { task_id: first.task_id, candidate_oid: candidate.candidate_oid,
    changes: candidate.changes, content: candidateContent }

  stage = '4. assert the configured acceptance command passed'
  assert.equal(candidate.verify_exit, 0, 'candidate has no successful acceptance result')
  steps.s04_acceptance = { task_id: first.task_id, verify_exit: candidate.verify_exit }

  stage = '5. pending review'
  steps.s05_pending_review = approval
  assert.equal(git('rev-parse', 'dev').trim(), devHead, 'dev moved before approval')

  stage = '6-7. user approves; merge lands on dev'
  const merged = await approveMerge(first, approval, 's06')
  const fileCommit = git('log', '-1', '--format=%H', 'dev', '--', 'hello.txt').trim()
  steps.s07_merge = { ...merged, branch: git('rev-parse', '--abbrev-ref', 'HEAD').trim(), file_commit: fileCommit,
    dev_contains_commit: git('branch', '--contains', fileCommit, '--format=%(refname:short)').split('\n').includes('dev'),
    content: git('show', 'dev:hello.txt'), git_log: git('log', '-3', '--format=%h %s', 'dev').trimEnd().split('\n'),
    branches: git('branch', '--format=%(refname:short)').trimEnd().split('\n') }
  assert.equal(steps.s07_merge.branch, 'dev')
  assert.equal(steps.s07_merge.content, 'hello')
  assert(fileCommit && fileCommit !== devHead && steps.s07_merge.dev_contains_commit)
  await openConversation(lead.id)
  await page.getByRole('button', { name: /^完成 · 已合并到项目/ }).first().waitFor({ timeout: liveWait })
  steps.s07_merge.follow_up_category = '完成'
  await shot('s07-merged')

  stage = '8. send messages while a task runs'
  const long = await sendChat(lead.id, '新建 wordcount.go，实现 func Count(s string) int 统计单词数，配上表驱动的 wordcount_test.go，跑 go test ./... 通过后交付。')
  const second = await poll('second Codex task', () => codexTask(lead, long.message_seq, [first.task_id]), liveWait)
  await poll('second task leased', () => liveLeases(second.task_id) > 0, liveWait)
  await openConversation(lead.id)
  const team = page.getByRole('complementary', { name: '团队' })
  if (!(await team.isVisible())) await navTab('团队栏').click()
  await team.locator('.bc-slot.bc-card').filter({ hasText: /Codex/i }).first().click()
  const stopButton = page.getByRole('button', { name: '叫停', exact: true })
  await stopButton.waitFor({ timeout: liveWait })
  const extra = []
  for (const body of ['测试名用 TestCount。', '空字符串应该返回 0。']) extra.push(await sendChat(second.conversation_id, body))
  steps.s08_messages = { task_id: second.task_id, sent: extra.map(m => m.id),
    delivery: sqlite(`SELECT message_id,state FROM bot_inbox WHERE message_id IN (${extra.map(m => literal(m.id)).join(',')}) AND copy=0`) }
  await shot('s08-running')

  stage = '9. stop mid-run'
  await stopButton.click()
  const confirmation = page.getByRole('dialog', { name: '叫停这个任务？' }).and(page.locator('[data-state=open]'))
  await confirmation.waitFor()
  assert.equal(await page.locator('.bc-scrim').count(), 1)
  assert(await confirmation.getByRole('button', { name: '取消', exact: true }).evaluate(el => document.activeElement === el))
  await confirmation.getByRole('button', { name: '叫停', exact: true }).click()
  await confirmation.waitFor({ state: 'hidden' })
  const stopped = await poll('task cancelled and lease released', () => {
    const s = taskState(second.task_id)
    return s?.state === 'cancelled' && liveLeases(second.task_id) === 0 && s
  }, liveWait)
  const stopSeq = sqlite(`SELECT coalesce(max(message_seq),0) AS seq FROM bot_messages WHERE conversation_id=${literal(lead.id)}`)[0].seq
  await delay(40000) // longer than one scheduler retry period
  const rerun = codexTask(lead, stopSeq + 1, [first.task_id, second.task_id])
  steps.s09_stop = { ...stopped, leases_live: liveLeases(second.task_id), state_after_40s: taskState(second.task_id)?.state,
    session_state: sqlite(`SELECT json_extract(record,'$.State') AS s FROM bot_agent_sessions WHERE task_id=${literal(second.task_id)}`)[0]?.s,
    rerun_task: rerun?.task_id ?? null,
    open_blocked_todos: sqlite(`SELECT count(*) AS n FROM bot_todos WHERE source_id=${literal(second.task_id)} AND closed_at=0`)[0].n }
  assert.equal(steps.s09_stop.state_after_40s, 'cancelled')
  assert.equal(steps.s09_stop.leases_live, 0)
  assert.equal(rerun, undefined, 'stopped task was dispatched again')
  steps.s09_stop.receipts = await settledReceiptStates(extra)
  await shot('s09-stopped')
  await stop()
  await start()
  await page.evaluate(id => { location.hash = `#/conversation=${encodeURIComponent(id)}` }, second.conversation_id)
  steps.s09_stop.receipts_after_restart = await settledReceiptStates(extra)
  assert.deepEqual(steps.s09_stop.receipts_after_restart, steps.s09_stop.receipts)

  stage = '9. verify stopped task follow-up in the lead conversation'
  await openConversation(lead.id)
  await page.getByRole('button', { name: /^完成 · 助手已叫停/ }).first().waitFor({ timeout: liveWait })
  steps.s09_stop.follow_up_category = '完成'
  await shot('s09-stop-follow-up')

  stage = '10. dispatch a new task and run it to completion'
  const again = await sendChat(lead.id, '重新来：新建 wordcount.go（func Count(s string) int）和 wordcount_test.go，go test ./... 通过后交付。')
  const third = await poll('third Codex task', () => codexTask(lead, again.message_seq, [first.task_id, second.task_id]), liveWait)
  const thirdApproval = await waitPendingMerge(third)
  const thirdMerged = await approveMerge(third, thirdApproval, 's10')
  steps.s10_complete = { ...thirdMerged, files: git('ls-tree', '--name-only', 'dev').trimEnd().split('\n'),
    git_log: git('log', '-2', '--format=%h %s', 'dev').trimEnd().split('\n') }
  assert(steps.s10_complete.files.includes('wordcount_test.go'))

  stage = '11. new topic with project ownership'
  await openConversation(lead.id)
  const topicAsk = await sendChat(lead.id, '另一个问题：wordcount 现在怎么处理中文标点？只回答，不要改文件。')
  const topic = await poll('second request topic', () => sqlite(`SELECT m.topic_id,t.project_id,t.title,
      (SELECT topic_id FROM messages WHERE id=${literal(again.id)}) AS previous_topic
    FROM messages m JOIN topics t ON t.id=m.topic_id WHERE m.id=${literal(topicAsk.id)}`)[0])
  steps.s11_topic = topic
  assert.equal(topic.project_id, lead.project_id)
  assert.notEqual(topic.topic_id, topic.previous_topic)

  await verifyAppearance()
}

async function verifyAppearance() {
  stage = '12. light and dark screenshots'
  const steps = report.steps
  const backgrounds = {}
  for (const theme of ['light', 'dark']) {
    backgrounds[theme] = await setAppearance(theme)
    await shot(`s12-${theme}`)
  }
  assert.notEqual(backgrounds.light, backgrounds.dark)
  steps.s12_screens = ['s12-light.png', 's12-dark.png']
  steps.s12_backgrounds = backgrounds
}

try {
  for (const dir of [evidence, state, home, project, env.HOME, env.TMPDIR, env.SOUS_LOG_DIR]) await mkdir(dir, { mode: 0o700 })
  git('init', '--quiet', '--initial-branch=main')
  git('-c', 'user.name=Sous E2E', '-c', 'user.email=sous-e2e@example.invalid', 'commit', '--quiet', '--allow-empty', '-m', 'E2E fixture')
  if (full) {
    await writeFile(join(project, 'go.mod'), 'module example.invalid/wordcount\n\ngo 1.27\n')
    git('checkout', '--quiet', '-b', 'dev')
    git('add', 'go.mod')
    git('-c', 'user.name=Sous E2E', '-c', 'user.email=sous-e2e@example.invalid', 'commit', '--quiet', '-m', 'go module')
  }
  const executablePath = process.env.SOUS_TEST_CHROMIUM
  browser = await chromium.launch({ executablePath, headless: true, env })
  stage = 'desktop login'
  await start()
  if (dry) {
    stage = 'model setup (skip)'
    const skip = page.getByRole('button', { name: '稍后再选，先看看', exact: true })
    await skip.or(page.getByRole('button', { name: '新建项目', exact: true })).first().waitFor()
    await shot('01-before-model')
    stage = 'open project and enter lead conversation'
    await openProject()
    const [counts] = sqlite("SELECT (SELECT count(*) FROM bot_messages WHERE origin='user') AS user_messages, (SELECT count(*) FROM bot_turns) AS turns")
    assert.equal(counts.user_messages, 0)
    assert.equal(counts.turns, 0)
    report.steps.no_model = counts
    await verifyAppearance()
  } else if (full) {
    await fullLoop()
  } else {
    await liveLoop()
  }
  report.ok = true
} catch (error) {
  report.ok = false
  report.failed_stage = stage
  // Live failures may include provider-supplied credential text; do not emit it.
  report.error = dry ? error.message : error.name
  if (!dry && report.steps.project) {
    try {
      const redact = text => process.env.OOB_MODEL_KEY ? text.replaceAll(process.env.OOB_MODEL_KEY, '[redacted]') : text
      report.failure_db = {
        tasks: sqlite(`SELECT id,helper,state,reason FROM auto_work WHERE project_id=${literal(report.steps.project.project_id)}`)
          .map(task => ({ ...task, reason: redact(task.reason) })),
        open_todos: sqlite(`SELECT t.id,t.kind,t.source_id,t.reason_code,COALESCE(json_extract(b.flags,'$.merge_todo.reason'),'') AS merge_reason
          FROM bot_todos t JOIN bot_messages b ON b.id=t.message_id WHERE t.closed_at=0`),
      }
      if (page) report.failure_team = (await page.locator('.bc-team .bc-slot small').allTextContents()).map(redact)
    } catch { report.failure_db_unavailable = true }
  }
  if (page) await shot('blocked').catch(() => {})
} finally {
  try {
    await stop()
    await browser?.close()
    if (dry && report.ok) await rm(state, { recursive: true, force: true })
    else report.state_retained = true
  } catch {
    report.ok = false
    report.cleanup_failed = true
    await browser?.close().catch(() => {})
  }
  if (!dry && !report.ok) {
    try { report.diagnostics = await collectDiagnostics() }
    catch { report.diagnostics_unavailable = true }
  }
  if (modelMeter) {
    await new Promise(resolve => { modelMeter.close(resolve); modelMeter.closeAllConnections() })
  }
  report.browser_off_origin_blocked = externalBlocked
  await writeFile(join(evidence, 'report.json'), `${JSON.stringify(report, null, 2)}\n`, { mode: 0o600 })
  console.log(JSON.stringify({ ...report, evidence }))
  if (!report.ok) process.exitCode = 1
}
