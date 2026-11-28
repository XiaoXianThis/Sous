import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import { createHash, randomUUID } from 'node:crypto'
import { constants as fsConstants } from 'node:fs'
import { copyFile, lstat, mkdir, mkdtemp, readdir, readFile, realpath, rm, stat, writeFile } from 'node:fs/promises'
import { createServer } from 'node:http'
import { request as httpsRequest } from 'node:https'
import { join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { setTimeout as delay } from 'node:timers/promises'
import { installDesktopBridge } from './desktop-bridge.mjs'
import { assertNoGuestMachines } from './guest-shutdown.mjs'
import { activeAgentExecution, closedRows, rows } from './sqlite-evidence.mjs'
import { requestEvidence, trackUpstream, upstreamEvidence } from './upstream-evidence.mjs'
import { forwardUpstream } from './upstream-meter.mjs'
import { honestUnverifiedRelay } from './relay-evidence.mjs'
import { kvQueries, runKVProject, safeEvidenceText, verifyKVEvidence } from './kv-project.mjs'
import { startKVModel } from './kv-model.mjs'
import { toolchain as kvToolchain } from './kv-fixture.mjs'

const recentResponseRequests = []

const shellPath = execFileSync('getconf', ['PATH'], { encoding: 'utf8' }).trim()
const literal = value => `'${value.replaceAll("'", "''")}'`

const knownLabel = (value, labels) => labels.includes(value) ? value : 'other'
const failureKind = error => knownLabel(error?.name, ['AssertionError', 'TimeoutError', 'TypeError', 'SyntaxError', 'Error'])
const modelFailureCauses = new Set(['rate_limited', 'quota_exhausted', 'auth_failed', 'model_unavailable',
  'bad_request', 'context_too_long', 'upstream_error', 'timeout', 'network', 'stream_error'])

function chatEvidence(sqlite, messageId) {
  // Match the persisted claim, not the latest turn or the highest input_seq:
  // a turn can claim several messages, and a later turn can retry this one.
  return sqlite(`WITH related AS (
    SELECT id,message_seq,conversation_id,'request' AS kind FROM bot_messages WHERE id=${literal(messageId)}
    UNION ALL
    SELECT b.id,b.message_seq,b.conversation_id,'handoff' AS kind
    FROM bot_messages b JOIN messages m ON m.id=b.id
    WHERE b.handoff_by='sup' AND m.original_message_id=${literal(messageId)}
  )
  SELECT r.kind,r.message_seq,i.state AS delivery_state,coalesce(i.processed_at,0)>0 AS processed,
    t.turn_no,t.state AS turn_state,t.reason AS turn_reason,
    json_extract(f.payload,'$.cause') AS cause,json_extract(f.payload,'$.http_status') AS http_status,
    (SELECT count(*) FROM bot_turn_steps s WHERE s.conversation_id=t.conversation_id AND s.turn_no=t.turn_no AND s.tool='@model') AS model_attempts,
    (SELECT count(*) FROM bot_turn_steps s WHERE s.conversation_id=t.conversation_id AND s.turn_no=t.turn_no AND s.tool<>'@model') AS tool_steps
  FROM related r JOIN conversations c ON c.id=r.conversation_id
  LEFT JOIN bot_agent_sessions a ON a.conversation_id=c.id
  LEFT JOIN bot_inbox i ON i.message_id=r.id AND i.copy=0 AND i.recipient=coalesce('agent:'||a.id,'bot:'||c.bot_id)
  LEFT JOIN bot_turns t ON t.conversation_id=r.conversation_id AND t.bot_id=c.bot_id AND EXISTS (
    SELECT 1 FROM json_each(t.inputs) input
    WHERE json_extract(input.value,'$.id')=r.id AND json_extract(input.value,'$.seq')=r.message_seq
      AND coalesce(json_extract(input.value,'$.signal'),0)=0 AND coalesce(json_extract(input.value,'$.copy'),0)=0
  ) LEFT JOIN events f ON f.seq=(SELECT max(e.seq) FROM events e WHERE e.thread_id=c.thread_id AND e.type='bot.turn.finished'
    AND json_extract(e.payload,'$.conversation_id')=c.id AND json_extract(e.payload,'$.turn_no')=t.turn_no)
  ORDER BY r.message_seq,t.turn_no`).map(row => ({ ...row,
    cause: modelFailureCauses.has(row.cause) ? row.cause : null,
    http_status: Number.isInteger(row.http_status) && row.http_status >= 100 && row.http_status <= 599 ? row.http_status : null,
    turn_reason: knownLabel(row.turn_reason, [null, '', 'authority_changed', 'step_changed', 'uncertain_effect',
      'model_failed', 'model_limit', 'tool_arguments', 'execution_failed', 'snapshot_changed']),
  }))
}

function findTaskReceipt(sqlite, leadId, taskId, afterSeq, outcome = 'merged') {
  const reportId = `task-report-${createHash('sha256').update(`${taskId}\0${outcome}`).digest('hex')}`
  return sqlite(`SELECT b.id,b.message_seq FROM bot_messages b
    WHERE b.id=${literal(reportId)} AND b.conversation_id=${literal(leadId)} AND b.sender='system' AND b.origin='system' AND b.kind='report'
      AND b.message_seq>${afterSeq} AND json_extract(b.flags,'$.presentation')='event'
      AND EXISTS (SELECT 1 FROM json_each(b.about) a
        WHERE json_extract(a.value,'$.type')='task' AND json_extract(a.value,'$.id')=${literal(taskId)})`)[0]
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
  const sqlite = sql => closedRows(path, sql)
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
  const receipt = findTaskReceipt(sqlite, merge?.lead_id ?? leads[0].id, merge?.task_id ?? '', merge?.first_seq ?? 0)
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
assert(args.length === 1 && ['--dry', '--timeline', '--live', '--full', '--go-todo', '--go-todo-restart', '--kv-project'].includes(args[0]), 'Usage: node oob-loop.mjs --dry | --timeline | --live | --full | --go-todo | --go-todo-restart | --kv-project | --check-db <state-dir>')
const kv = args[0] === '--kv-project', kvLive = kv && process.env.OOB_KV_LIVE === '1'
assert(!(kvLive && process.env.OOB_KV_AUTO_RETRY === '1'), 'KV failure injection is offline-only')
const timelineOnly = args[0] === '--timeline', restartOnly = args[0] === '--go-todo-restart'
const goTodo = args[0] === '--go-todo' || restartOnly
const dry = args[0] === '--dry' || timelineOnly, full = args[0] === '--full'
const root = new URL('../../../../', import.meta.url)
const bundle = process.env.SOUS_TEST_E2E_BUNDLE ? resolve(process.env.SOUS_TEST_E2E_BUNDLE) : fileURLToPath(new URL('build/desktop/e2e/sous.app/', root))
const runs = fileURLToPath(new URL('work/tmp/desktop-out-of-box/runs/', root))
const { chromium } = await import('playwright-core')
await mkdir(runs, { recursive: true, mode: 0o700 })
const run = await mkdtemp(join(runs, kv ? (kvLive ? 'kv-live-' : 'kv-offline-') : dry ? 'dry-' : 'live-'))
const evidence = join(run, 'evidence'), state = join(run, 'state')
const home = join(state, 'sous'), project = join(state, 'test-project'), peerProject = join(state, 'test-peer')
const env = { PATH: shellPath, HOME: join(state, 'user'), TMPDIR: join(state, 'tmp'),
  SOUS_HOME: home, SOUS_LOG_DIR: join(state, 'logs'), SOUS_E2E_PROJECT: project }
const db = join(home, 'workspace', 'hub.db')
let workspaceStopped = false
const sqlite = sql => workspaceStopped ? closedRows(db, sql, env) : rows(db, sql, env)
const gitAt = (dir, ...argv) => execFileSync('git', ['-C', dir, ...argv], { env: { ...env, GIT_OPTIONAL_LOCKS: '0' }, encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] })
const git = (...argv) => gitAt(project, ...argv)
const verifySignature = () => execFileSync('codesign', ['--verify', '--deep', '--strict', bundle], { stdio: 'ignore' })
if (kv) verifySignature()
const version = execFileSync('plutil', ['-extract', 'CFBundleShortVersionString', 'raw', '-o', '-', join(bundle, 'Contents/Info.plist')], { env: { PATH: shellPath }, encoding: 'utf8' }).trim()
assert.equal(version, 'dev', 'Expected the dev E2E bundle')

let browser, context, page, app, exited, origin, lastChatId, stage = 'setup', externalBlocked = 0
const report = { mode: args[0].slice(2), steps: {} }
const stopOnUpstreamFailure = goTodo && process.env.OOB_GO_TODO_STOP_ON_UPSTREAM_FAILURE === '1'
const upstreamStop = new AbortController()

async function poll(label, read, timeout = 20000, signal = upstreamStop.signal, interval = 200) {
  const deadline = Date.now() + timeout
  do {
    signal?.throwIfAborted()
    const value = await read()
    if (value) return value
    await delay(interval, undefined, { signal: signal ?? undefined })
  } while (Date.now() < deadline)
  throw Object.assign(new Error(`${label}: timeout`), { name: 'TimeoutError' })
}

async function start(selectedProject = project) {
  const viewport = goTodo || kv ? { width: 1440, height: 900 } : { width: 1180, height: 780 }
  context = await browser.newContext({ viewport, serviceWorkers: 'block' })
  context.on('weberror', event => {
    const error = event.error()
    ;(report.browser_errors ??= []).push(dry ? error.message : failureKind(error))
  })
  workspaceStopped = false
  app = spawn(join(bundle, 'Contents/MacOS/sous-desktop'), ['--e2e'], {
    env: { ...env, SOUS_E2E_PROJECT: selectedProject }, cwd: state, stdio: 'ignore',
  })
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
  }, 6000, null)
  if (app?.pid) {
    try { assertNoGuestMachines(home, bundle) }
    catch (error) { report.cleanup = error.code === 'isolated_guest_remaining' ? error.code : 'guest_exit_unconfirmed'; throw error }
  }
  workspaceStopped = true
  context = page = app = exited = origin = undefined
}

// Never record Playwright traces, raw provider responses, or credential fields.
async function shot(name) {
  if (kv && !name.startsWith('kv-')) name = `kv-${name}`
  await page.screenshot({ path: join(evidence, `${name}.png`),
    mask: [page.locator('input[type="password"], input[type="url"]'), page.getByRole('alert')], timeout: 8000 })
}

// For animated panels, visible is true before the entrance finishes.
const openDialog = () => page.getByRole('dialog').and(page.locator('[data-state=open]'))
const mergePath = task => `/api/v1/auto-tasks/${task.task_id}/merge`
async function openApproval(task, trigger) {
  const [detail] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === `/api/v1/auto-tasks/${task.task_id}` && r.request().method() === 'GET' && r.ok()),
    trigger.click(),
  ])
  const { merge } = await detail.json()
  assert.match(merge?.approval?.approval_version ?? '', /^[0-9a-f]{64}$/u, 'preview did not return an approval version')
  return merge.approval
}
function checkApproval(response, selection) {
  assert.equal(response.status(), 202, 'preview approval did not enter the delivery queue')
  assert.deepEqual(response.request().postDataJSON(), selection, 'POST did not use the selection from the opened preview')
}

async function waitInView(locator, timeout = liveWait) {
  await locator.waitFor({ timeout })
  await locator.scrollIntoViewIfNeeded({ timeout })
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

async function openProject(selectedProject = project, name = 'test-project') {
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
  const directory = await realpath(selectedProject)
  const binding = await poll('project binding', () => sqlite(`SELECT project_id FROM auto_work_grants WHERE directory = ${literal(directory)}`)[0])
  report.steps.project = { project_id: binding.project_id, bound: true }
  const list = await context.request.get(`${origin}/api/v1/conversations`, { maxRedirects: 0, timeout: 5000 })
  report.steps.bot_api = { conversations_status: list.status() }
  assert(list.ok(), `Project bound; GET /api/v1/conversations returned ${list.status()} in the bundled Hub`)
  const lead = await poll('project lead projection', () => sqlite(`SELECT c.id, b.id AS bot_id FROM conversations c
    JOIN bots b ON b.id=c.bot_id WHERE c.kind='main' AND b.kind='lead' AND b.project_id=${literal(binding.project_id)}`)[0])
  const title = page.getByRole('button', { name: `${name}资料`, exact: true })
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
let modelMeter, modelConfig, kvModel, evidenceForbidden = []

async function preflightGoModel(probe, counts, single = false) {
  const interval = 300000
  const deadline = performance.now() + 3600000
  const preflight = report.model_preflight = { attempts: [] }
  const finish = outcome => {
    preflight.outcome = outcome
    console.log(JSON.stringify({ model_preflight: { utc: new Date().toISOString(), outcome,
      status: preflight.attempts.at(-1)?.status ?? null } }))
    if (outcome === 'ready') return
    report.error = `model_preflight_${outcome}`
    throw new Error('Model preflight did not authorize desktop startup')
  }
  while (performance.now() < deadline) {
    if (counts.total >= counts.limit) return finish('budget_exhausted')
    const timeout = Math.floor(Math.min(30000, deadline - performance.now()))
    if (timeout <= 0) break
    const result = await probe(timeout)
    const attempt = { utc: new Date().toISOString(), ...result }
    preflight.attempts.push(attempt)
    console.log(JSON.stringify({ model_preflight_attempt: attempt }))
    if (performance.now() >= deadline) break
    if (result.status === 200) return finish(counts.total < counts.limit ? 'ready' : 'budget_exhausted')
    if (result.status === null) return finish(result.transport)
    if (result.status < 500 || result.status > 599) return finish('http_rejected')
    if (single) return finish('http_5xx')
    if (counts.total >= counts.limit) return finish('budget_exhausted')
    if (deadline - performance.now() <= interval) break
    await delay(interval)
  }
  return finish('deadline')
}

async function startModelMeter() {
  const base = new URL(process.env.OOB_MODEL_BASE_URL ?? '')
  const model = process.env.OOB_MODEL_ID
  const key = process.env.OOB_MODEL_KEY
  const configuredLimit = Number(process.env.OOB_MODEL_HTTP_LIMIT ?? (restartOnly ? 30 : goTodo ? 60 : 80))
  const limit = kvLive ? Math.min(process.env.OOB_MODEL_HTTP_LIMIT === undefined ? 60 : configuredLimit, 60)
    : goTodo ? Math.min(configuredLimit, restartOnly ? 30 : stopOnUpstreamFailure ? 100 : 60) : configuredLimit
  if (restartOnly) assert(stopOnUpstreamFailure, 'Restart-only live requires strict stop')
  if (goTodo && stopOnUpstreamFailure) assert(process.env.OOB_GO_TODO_PREFLIGHT_BODY, 'Strict Go CLI live requires a full-shape preflight')
  assert(base.protocol === 'https:' && !base.username && !base.password && !base.search && !base.hash)
  assert(model && key && Number.isSafeInteger(limit) && limit > 0 && limit <= 200)
  if (kvLive) evidenceForbidden.push(key, base.href, base.host, base.hostname)
  const prefix = `/${randomUUID()}`
  const counts = { total: 0, responses: 0, models: 0, rejected_at_limit: 0, limit,
    upstream: { responses: upstreamEvidence(), models: upstreamEvidence() } }
  report.model_http = counts
  const targetFor = route => {
    const target = new URL(base)
    target.pathname = `${base.pathname.replace(/\/+$/, '')}/${route}`
    return target
  }
  const reserve = route => {
    if (counts.total >= limit) return false
    counts.total++
    counts[route]++
    return true
  }
  if (goTodo) {
    counts.preflight = 0 // Subset of responses and total, not a separate budget.
    const dispatchBodyPath = process.env.OOB_GO_TODO_PREFLIGHT_BODY
    let body
    if (dispatchBodyPath) {
      // A trusted loopback capture of the signed bundle's synthetic Go fixture.
      // Keep the complete tool and context shape; never load a live conversation.
      const captured = await realpath(dispatchBodyPath)
      const scratch = await realpath(fileURLToPath(new URL('work/tmp/', root)))
      assert(captured.startsWith(`${scratch}${process.platform === 'win32' ? '\\' : '/'}`), 'Use a local scratch capture')
      assert((await stat(captured)).size <= 256 * 1024, 'Dispatch preflight capture too large')
      const dispatch = JSON.parse(await readFile(captured, 'utf8'))
      assert(dispatch.stream === true && dispatch.store === false && typeof dispatch.instructions === 'string' &&
        dispatch.input?.length === 2 && dispatch.tools?.length === 27 && dispatch.tools.every(tool => tool.type === 'function'),
      'Expected the complete Go fixture dispatch')
      assert(!dispatch.tools.some(tool => JSON.stringify(tool.parameters).includes('"uniqueItems":')), 'Dispatch capture still includes the incompatible keyword')
      body = JSON.stringify({ ...dispatch, model, max_output_tokens: 64 })
      report.preflight_shape = { kind: 'complete_dispatch', input_items: dispatch.input.length,
        tools: dispatch.tools.length, body_bytes: Buffer.byteLength(body), max_output_tokens: 64 }
    } else {
      body = JSON.stringify({ model, input: [{ role: 'user', content: [{ type: 'input_text', text: 'Reply OK.' }] }],
        stream: true, store: false, max_output_tokens: 16 })
    }
    await preflightGoModel(timeout => {
      assert(reserve('responses'), 'Preflight request exceeded the shared budget')
      counts.preflight++
      const summary = counts.upstream.responses
      const observation = trackUpstream(summary)
      const signal = AbortSignal.timeout(timeout)
      return new Promise(resolve => {
        let finished = false
        const up = httpsRequest(targetFor('responses'), { method: 'POST', signal, headers: {
          authorization: `Bearer ${key}`, accept: 'text/event-stream', 'content-type': 'application/json',
          'content-length': Buffer.byteLength(body),
        } }, response => {
          response.on('error', () => {}) // The body is deliberately discarded after headers.
          if (finished) { response.destroy(); return }
          finished = true
          const status = observation.status(response.statusCode)
          if (status === null) {
            observation.noStatus('request_error')
            summary.transport.request_error++
          }
          resolve({ status, transport: status === null ? 'request_error' : null })
          // Only the wire status is needed. Never read a body or follow redirects.
          response.destroy()
        })
        up.on('error', () => {
          if (finished) return
          finished = true
          const transport = signal.aborted ? 'request_timeout' : 'request_error'
          observation.noStatus(transport)
          summary.transport[transport]++
          resolve({ status: null, transport })
        })
        up.end(body)
      })
    }, counts, Boolean(dispatchBodyPath))
  }
  const stopUpstream = (code, route, status = null) => {
    report.error = code
    report.upstream_stop = { route, status, total: counts.total }
    upstreamStop.abort(new Error(code))
  }
  const server = createServer((req, res) => {
    const route = req.url === `${prefix}/responses` && req.method === 'POST' ? 'responses'
      : req.url === `${prefix}/models` && req.method === 'GET' ? 'models' : ''
    if (!route) { res.writeHead(404).end(); return }
    if (upstreamStop.signal.aborted) { res.writeHead(429).end(); return }
    if (!reserve(route)) {
      counts.rejected_at_limit++
      res.writeHead(429).end()
      if (kvLive || stopOnUpstreamFailure) stopUpstream('model_budget_exhausted', route)
      return
    }
    const headers = { authorization: `Bearer ${key}`, accept: req.headers.accept ?? '*/*' }
    for (const name of ['content-type', 'content-length']) {
      if (req.headers[name]) headers[name] = req.headers[name]
    }
    const summary = counts.upstream[route]
    const requestNo = counts[route]
    const body = route === 'responses' ? requestEvidence() : null
    const capture = complete => {
      const metadata = body?.finish(complete)
      if (!metadata) return
      recentResponseRequests.push({ request_no: requestNo, ...metadata })
      if (recentResponseRequests.length > 12) recentResponseRequests.shift()
    }
    if (body) {
      req.on('data', chunk => body.push(chunk))
      req.on('end', () => capture(true))
    }
    forwardUpstream({ req, res, summary, target: targetFor(route), headers, request: httpsRequest,
      signal: upstreamStop.signal, stopOn5xx: stopOnUpstreamFailure,
      onStop: status => stopUpstream('model_http_5xx', route, status), onClose: () => capture(false) })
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
  lastChatId = undefined
  delete report.last_chat_http_status
  const input = page.getByRole('textbox', { name: '发消息', exact: true })
  await input.fill(body)
  const [response] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === `/api/v1/conversations/${id}/messages` && r.request().method() === 'POST'),
    input.press('Enter'),
  ])
  report.last_chat_http_status = response.status()
  assert.equal(response.status(), 202)
  const { message_id: messageId } = await response.json()
  lastChatId = messageId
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
  const model = modelConfig ??= await startModelMeter()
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
  report.steps.agent.team_status_visible = true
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
  await rowBy('bot-row', approval.id).and(page.locator('button.bc-row')).or(rowBy('bot-row', approval.id).locator('button.bc-row')).click()
  const taskCard = rowBy('task-card', task.task_id)
  await taskCard.waitFor()
  assert.equal(await taskCard.count(), 1)
  await taskCard.getByText('审查已通过，等你确认合并', { exact: true }).waitFor()
  assert.doesNotMatch(await taskCard.innerText(), /需要重新审查/)
  const selection = await openApproval(task, taskCard.getByRole('button', { name: '详情', exact: true }))
  const approve = openDialog().getByRole('button', { name: '合并', exact: true })
  await approve.waitFor()
  await shot('05b-review-candidate')
  const [accepted] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === mergePath(task) && r.request().method() === 'POST' && r.status() !== 401),
    approve.click(),
  ])
  report.steps.approval_http_status = accepted.status()
  checkApproval(accepted, selection)
  const { approval_id: approvalId } = await accepted.json()
  const merged = await poll('manual approval consumed and merge persisted', () => sqlite(`SELECT m.task_id,m.candidate_rev,m.state,p.id AS approval_id,p.approval_seq
    FROM bot_merge_entries m JOIN bot_merge_approvals p ON p.task_id=m.task_id AND p.candidate_rev=m.candidate_rev
    WHERE m.task_id=${literal(task.task_id)} AND m.candidate_rev=${approval.candidate_rev}
      AND m.state='merged' AND p.id=${literal(approvalId)} AND p.consumed_by<>''`)[0], liveWait)
  const content = await readFile(join(project, 'hello.txt'), 'utf8')
  const fileCommit = git('log', '-1', '--format=%H', '--', 'hello.txt').trim()
  report.steps.merge = { ...merged, file_commit: fileCommit, exact_content: content === 'hello' }
  assert.equal(content, 'hello')
  assert(fileCommit && fileCommit !== initialHead)
  assert.equal(git('show', 'HEAD:hello.txt'), 'hello')
  stage = '5c. verify persisted merge success receipt in lead conversation'
  const mergeReceipt = await poll('merge success receipt', () => findTaskReceipt(sqlite, lead.id, task.task_id, request.message_seq))
  report.steps.merge_receipt = mergeReceipt
  await page.keyboard.press('Escape')
  await page.getByRole('dialog').waitFor({ state: 'detached' })
  await openConversation(lead.id)
  await waitInView(taskCard.getByText('完成 · 已合并', { exact: true }))
  assert.equal(await taskCard.count(), 1)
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
  const folded = rowBy('locate', handoff.id)
  await folded.locator('.bc-handoff').waitFor()
  assert.equal(await folded.locator('.bc-user-bubble, .bc-bot-message, details[open]').count(), 0)
  await shot('06b-handoff-copy')

  stage = '6b. verify lead processed the handoff copy and replied to it'
  const reply = await poll('processed handoff and durable linked lead reply', () => findLeadReply(sqlite, lead, handoff), liveWait)
  report.steps.lead_reply = reply
  assert.equal(reply.reply_conversation, lead.id)
  await folded.getByRole('button', { name: '已回复', exact: true }).click()
  await rowBy('locate', reply.reply_id).locator('.bc-bot-bubble, .bc-bot-message').first().waitFor()
  await rowBy('locate', reply.reply_id).and(page.locator('.bc-located')).waitFor()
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
const taskState = taskId => sqlite(`SELECT state FROM auto_work WHERE id=${literal(taskId)}`)[0]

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
  const settings = openDialog()
  await settings.getByRole('navigation', { name: '设置分类' }).getByRole('button', { name: '通用', exact: true }).click()
  await settings.getByRole('radio', { name: theme === 'light' ? '浅色' : '深色', exact: true }).click()
  await page.locator(`html[data-theme="${theme}"]`).waitFor({ state: 'attached' })
  await settings.getByRole('button', { name: '关闭设置', exact: true }).click()
  await page.getByRole('dialog').waitFor({ state: 'detached' })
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
  await rowBy('bot-row', approval.id).and(page.locator('button.bc-row')).or(rowBy('bot-row', approval.id).locator('button.bc-row')).click()
  await watchScrims()
  const taskCard = rowBy('task-card', task.task_id)
  await taskCard.waitFor()
  assert.equal(await taskCard.count(), 1)
  await taskCard.getByText('审查已通过，等你确认合并', { exact: true }).waitFor()
  assert.doesNotMatch(await taskCard.innerText(), /需要重新审查/)
  const selection = await openApproval(task, taskCard.getByRole('button', { name: '详情', exact: true }))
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
    page.waitForResponse(r => new URL(r.url()).pathname === mergePath(task) && r.request().method() === 'POST' && r.status() !== 401),
    approve.click(),
  ])
  checkApproval(accepted, selection)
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
    changes: candidate.changes, exact_content: true }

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
    exact_content: git('show', 'dev:hello.txt') === 'hello' }
  assert.equal(steps.s07_merge.branch, 'dev')
  assert(steps.s07_merge.exact_content)
  assert(fileCommit && fileCommit !== devHead && steps.s07_merge.dev_contains_commit)
  steps.s07_merge.receipt = await poll('merged task receipt', () => findTaskReceipt(sqlite, lead.id, first.task_id, handoff.message_seq))
  await openConversation(lead.id)
  await waitInView(rowBy('task-card', first.task_id).getByText('完成 · 已合并', { exact: true }))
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
  await delay(40000) // longer than one scheduler retry period
  const rerun = codexTask(lead, long.message_seq, [first.task_id, second.task_id])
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

  stage = '9. verify stopped task receipt in the lead conversation'
  steps.s09_stop.receipt = await poll('stopped task receipt after restart', () => findTaskReceipt(sqlite, lead.id, second.task_id, long.message_seq, 'cancelled'))
  await openConversation(lead.id)
  await waitInView(rowBy('task-card', second.task_id).getByText('完成 · 已叫停', { exact: true }))
  await shot('s09-stop-follow-up')

  stage = '10. dispatch a new task and run it to completion'
  const again = await sendChat(lead.id, '重新来：新建 wordcount.go（func Count(s string) int）和 wordcount_test.go，go test ./... 通过后交付。')
  const third = await poll('third Codex task', () => codexTask(lead, again.message_seq, [first.task_id, second.task_id]), liveWait)
  const thirdApproval = await waitPendingMerge(third)
  const thirdMerged = await approveMerge(third, thirdApproval, 's10')
  const completedFiles = git('ls-tree', '--name-only', 'dev').trimEnd().split('\n')
  assert(completedFiles.includes('wordcount_test.go'))
  steps.s10_complete = { ...thirdMerged, wordcount_test_present: true }

  stage = '11. new topic with project ownership'
  await openConversation(lead.id)
  const topicAsk = await sendChat(lead.id, '另一个问题：wordcount 现在怎么处理中文标点？只回答，不要改文件。')
  const topic = await poll('second request topic', () => sqlite(`SELECT m.topic_id,t.project_id,
      (SELECT topic_id FROM messages WHERE id=${literal(again.id)}) AS previous_topic
    FROM messages m JOIN topics t ON t.id=m.topic_id WHERE m.id=${literal(topicAsk.id)}`)[0])
  steps.s11_topic = topic
  assert.equal(topic.project_id, lead.project_id)
  assert.notEqual(topic.topic_id, topic.previous_topic)

  await verifyBackToLatest()
  await verifyAppearance()
}

async function verifyBackToLatest() {
  stage = 'timeline: return to the latest message'
  const timeline = page.locator('.bc-timeline')
  await timeline.evaluate(el => { el.scrollTop = 0 })
  const back = page.locator('.bc-back-latest')
  await back.waitFor()
  report.steps.back_to_latest = await back.evaluate(button => {
    const frame = button.closest('.bc-timeline-frame')
    const composer = frame.nextElementSibling.querySelector('.bc-composer')
    const rect = button.getBoundingClientRect()
    const box = composer.getBoundingClientRect()
    return { gap: box.top - rect.bottom, height: rect.height, center_offset: (box.left + box.right - rect.left - rect.right) / 2,
      padding: parseFloat(getComputedStyle(frame.querySelector('.bc-messages')).paddingBottom) }
  })
  const { gap, height, center_offset: offset, padding } = report.steps.back_to_latest
  assert.equal(gap, 8)
  assert(Math.abs(offset) <= 1)
  assert(padding >= height + 16)
  await shot('timeline-back-to-latest')
  await back.click()
  await back.waitFor({ state: 'hidden' })
}

async function seedGoTodo() {
  const files = {
    '.sous/toolchains': 'go 1.27.4\n',
    'go.mod': 'module example.invalid/todo\n\ngo 1.23\n',
    'main.go': `package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func usage() string {
	return "${restartOnly ? 'Usage: todo add|new <text>' : 'usage: todo add <text>'}"
}

func run(args []string, tasks *[]string) string {
	if len(args) == 1 && args[0] == "list" {
		return strings.Join(*tasks, "\\n")
	}
	if len(args) < 2 || ${restartOnly ? '(args[0] != "add" && args[0] != "new")' : 'args[0] != "add"'} {
		return usage()
	}
	task := strings.Join(args[1:], " ")
	*tasks = append(*tasks, task)
	return task
}

func main() {
	if err := cli(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func cli() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path := filepath.Join(home, ".todo.json")
	tasks, err := load(path)
	if err != nil {
		return err
	}
	before := len(tasks)
	out := run(os.Args[1:], &tasks)
	if len(tasks) != before {
		if err := save(path, tasks); err != nil {
			return err
		}
	}
	fmt.Println(out)
	return nil
}
`,
    'tasks.go': `package main

import (
	"encoding/json"
	"errors"
	"os"
)

func load(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var tasks []string
	err = json.Unmarshal(data, &tasks)
	return tasks, err
}

func save(path string, tasks []string) error {
	data, err := json.Marshal(tasks)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}
`,
    'main_test.go': `package main

import (
	"path/filepath"
	"testing"
)

func TestAdd(t *testing.T) {
	var tasks []string
	if got := run([]string{"add", "buy", "milk"}, &tasks); got != "buy milk" {
		t.Fatalf("got %q", got)
	}
	path := filepath.Join(t.TempDir(), "todo.json")
	if err := save(path, tasks); err != nil {
		t.Fatal(err)
	}
	tasks, err := load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := run([]string{"list"}, &tasks); got != "buy milk" {
		t.Fatalf("listed %q", got)
	}
}
`,
  }
  git('checkout', '--quiet', '-b', 'dev')
  await mkdir(join(project, '.sous'), { mode: 0o700 })
  for (const [path, content] of Object.entries(files)) await writeFile(join(project, path), content)
  git('add', '--', ...Object.keys(files))
  git('-c', 'user.name=Sous E2E', '-c', 'user.email=sous-e2e@example.invalid', 'commit', '--quiet', '-m', 'Seed Go todo CLI')
}

const latestDelivery = task => sqlite(`SELECT state,candidate_rev,record FROM bot_merge_entries
  WHERE task_id=${literal(task.task_id)} ORDER BY candidate_rev DESC LIMIT 1`)[0]
const deliveryTodo = (task, reason) => sqlite(`SELECT t.id,t.message_id,
    json_extract(b.flags,'$.merge_todo.revision') AS candidate_rev,
    json_extract(b.flags,'$.merge_todo.approval') AS approved
  FROM bot_todos t JOIN bot_messages b ON b.id=t.message_id
  WHERE t.source_id=${literal(task.task_id)} AND t.closed_at=0 AND t.kind='blocked_change'
    AND json_extract(b.flags,'$.merge_todo.reason')=${literal(reason)}`)[0]
const waitDeliveryTodo = (task, reason) => poll(`${reason} todo for ${task.task_id}`, () => deliveryTodo(task, reason), liveWait)
const goHead = () => git('rev-parse', 'dev').trim()

async function pairedShots(name, target) {
  for (const theme of ['light', 'dark']) {
    await setAppearance(theme)
    if (target) await waitInView(target)
    await shot(`${name}-${theme}`)
  }
}

async function captureNon5xxModelFailure(messageId, claims) {
  const signal = upstreamStop.signal
  if (!page || page.isClosed() || signal.aborted) return
  const failures = ['request', 'handoff'].flatMap(kind => {
    const last = claims.filter(row => row.kind === kind).at(-1)
    return last?.turn_state === 'blocked' && last.turn_reason === 'model_failed' && !(last.http_status >= 500) ? [last] : []
  })
  if (!failures.length) return
  const receipt = rowBy('locate', messageId).locator('[data-receipt-state="model_failed"]')
  const detail = receipt.getByRole('button', { name: '详情', exact: true })
  await detail.waitFor({ timeout: 3000 })
  signal.throwIfAborted()
  const cause = await receipt.getAttribute('data-cause', { timeout: 2000 })
  const actual = failures.find(row => row.cause === cause)
  assert(modelFailureCauses.has(cause) && actual, 'Visible failure cause did not match the terminal event')
  assert.match(await receipt.innerText({ timeout: 2000 }), /模型调用失败\s*·\s*\S/u)
  if (await detail.getAttribute('aria-expanded', { timeout: 2000 }) !== 'true') await detail.click({ timeout: 2000 })
  await receipt.locator('.bc-model-failure-detail').waitFor({ timeout: 2000 })
  report.model_failure_receipt = { coverage: 'observed', cause, http_status: actual.http_status, themes: [] }
  for (const theme of ['light', 'dark']) {
    signal.throwIfAborted()
    await setAppearance(theme)
    signal.throwIfAborted()
    await receipt.screenshot({ path: join(evidence, `go-model-failure-detail-${theme}.png`),
      mask: [page.getByRole('alert')], timeout: 2500 })
    report.model_failure_receipt.themes.push(theme)
  }
}

async function retryGoDispatch(lead, ask, failed, evidenceRow) {
  const original = rowBy('locate', ask.id)
  const bubble = original.locator('.bc-user-bubble')
  const receipt = original.locator('[data-receipt-state="model_failed"]')
  const retry = receipt.getByRole('button', { name: '重试', exact: true })
  const draft = sqlite(`SELECT json_extract(snapshot,'$.draft_id') AS id FROM bot_turns
    WHERE conversation_id=${literal(lead.id)} AND turn_no=${failed.turn_no}`)[0]?.id
  assert(draft, 'The failed turn must have its own draft identity')
  const noFailureBubble = async () => {
    await rowBy('locate', draft).waitFor({ state: 'detached' })
    assert.equal(sqlite(`SELECT count(*) AS n FROM bot_messages WHERE id=${literal(draft)}`)[0].n, 0)
  }
  const safeReceipt = async () => {
    await receipt.waitFor()
    assert.equal(await original.count(), 1)
    assert.equal(await receipt.count(), 1)
    assert.equal(await receipt.getByText(/^未回复 · 模型调用失败(?: · \S.*)?$/u).count(), 1)
    assert.equal(await receipt.getByRole('status').count(), 0)
    assert.equal(await retry.count(), 1)
    assert(await retry.isVisible() && await retry.isEnabled(), 'The original receipt does not allow retry')
    await noFailureBubble()
  }
  const retryEvents = () => sqlite(`SELECT e.seq,json_extract(e.payload,'$.turn_no') AS turn_no
    FROM events e JOIN conversations c ON c.thread_id=e.thread_id
    WHERE c.id=${literal(lead.id)} AND e.type='bot.turn.retry_requested' AND e.actor='user'
      AND json_extract(e.payload,'$.conversation_id')=c.id AND json_extract(e.payload,'$.message_id')=${literal(ask.id)}`)
  assert.deepEqual(retryEvents(), [])
  await safeReceipt()
  const originalText = await bubble.textContent()
  for (const theme of ['light', 'dark']) {
    await setAppearance(theme)
    await safeReceipt()
    // Crop to the allowlisted receipt, never the surrounding failure timeline.
    await receipt.screenshot({ path: join(evidence, `go-dispatch-${ask.message_seq}-model-failure-${theme}.png`),
      mask: [page.getByRole('alert')], timeout: 8000 })
  }
  const cooldownStart = performance.now()
  await delay(30000)
  evidenceRow.cooldown_ms = Math.round(performance.now() - cooldownStart)
  await safeReceipt()
  const path = `/api/v1/conversations/${encodeURIComponent(lead.id)}/messages/${encodeURIComponent(ask.id)}/retry`
  const [accepted] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === path && r.request().method() === 'POST'),
    retry.click(),
  ])
  evidenceRow.http_status = accepted.status()
  assert.equal(accepted.status(), 202)
  assert.equal(accepted.request().postDataJSON().turn_no, failed.turn_no)
  assert.equal((await accepted.json()).turn_no, failed.turn_no)
  const events = retryEvents()
  assert.equal(events.length, 1, 'Expected exactly one durable user retry request')
  assert.equal(events[0].turn_no, failed.turn_no)
  evidenceRow.retry_seq = events[0].seq
  const originals = sqlite(`SELECT id,message_seq FROM bot_messages WHERE conversation_id=${literal(lead.id)}
    AND sender='user' AND origin='user' AND message_seq>=${ask.message_seq}`)
  assert.deepEqual(originals, [ask], 'Retry must reuse the original message without resending it')
  assert.equal(await original.count(), 1)
  assert((await bubble.textContent()) === originalText, 'Retry changed the original message')
  await noFailureBubble()
  evidenceRow.original_preserved = true
  evidenceRow.failure_bubble_absent = true
}

async function todoRail() {
  const tab = navTab('待办')
  if (await tab.getAttribute('aria-current') !== 'page') await tab.click()
}

async function goTodoLoop() {
  stage = 'Go CLI: configure the model through desktop settings'
  await configureModel()
  stage = 'Go CLI: bind the isolated dev project'
  const lead = await openProject()
  const { steps } = report
  await pairedShots('go-00-project')
  const known = []
  const responseCounts = () => {
    const meter = report.model_http
    const { status, transport } = meter.upstream.responses
    return { requests: meter.responses, http_502: status[502] ?? 0,
      transport_errors: Object.values(transport).reduce((sum, count) => sum + count, 0) }
  }
  const dispatch = async (body, count = 1) => {
    await openConversation(lead.id)
    const before = responseCounts()
    const ask = await sendChat(lead.id, `${body}\n请把每项委派的验收命令字段填成 go test ./...，并在交给助手的任务说明中写明：隔离工作目录已从 dev 准备好，无需探查 Git 元数据；只检查任务点名的 Go 文件，将相关读取合在一起，简洁完成改动并运行 go test ./...。`)
    const tasks = []
    let recovery
    for (let n = 0; n < count; n++) {
      const task = await poll(`Codex dispatch ${n + 1} of ${count}`, async () => {
        const claims = chatEvidence(sqlite, ask.id).filter(row => row.kind === 'request' && row.turn_no !== null)
        const latest = claims.at(-1)
        if (latest?.turn_state === 'blocked' && latest.turn_reason === 'tool_arguments') {
          report.error = 'dispatch_tool_arguments'
          const receipt = rowBy('locate', ask.id).locator('[data-receipt-state="model_failed"]')
          for (const theme of ['light', 'dark']) {
            await setAppearance(theme)
            await receipt.getByText(/^未回复 · 工具参数无效(?: · 可能已部分执行)?$/).waitFor()
            await receipt.screenshot({ path: join(evidence, `go-dispatch-${ask.message_seq}-tool-arguments-${theme}.png`),
              mask: [page.getByRole('alert')], timeout: 8000 })
          }
          throw new Error('Dispatch stopped on repeated invalid tool arguments')
        }
        if (recovery) {
          if (!latest || latest.turn_no <= recovery.failed_turn || latest.turn_state === 'started') return
          recovery.successor_turn = latest.turn_no
          recovery.successor_state = latest.turn_state
          if (latest.turn_state === 'blocked' && latest.turn_reason === 'model_failed') {
            report.error = 'dispatch_model_failed'
            const after = responseCounts()
            const requests = after.requests - before.requests
            const http502 = after.http_502 - before.http_502
            const transportErrors = after.transport_errors - before.transport_errors
            const attempts = claims.reduce((sum, row) => sum + row.model_attempts, 0)
            recovery.upstream = { requests, http_502: http502, transport_errors: transportErrors,
              exhausted_on_502: requests > 0 && requests === attempts && requests === http502 && transportErrors === 0 }
          }
          assert.equal(latest.turn_state, 'done', 'Retry ended without completing; no further retry will be issued')
        } else if (latest && ['blocked', 'stopped'].includes(latest.turn_state)) {
          recovery = { message_seq: ask.message_seq, failed_turn: latest.turn_no, reason: latest.turn_reason, tool_steps: latest.tool_steps }
          ;(steps.go_dispatch_retries ??= []).push(recovery)
          if (stopOnUpstreamFailure) {
            report.error = 'dispatch_blocked'
            throw new Error('Dispatch stopped without retry')
          }
          assert(claims.length === 1 && latest.turn_reason === 'model_failed' && latest.tool_steps === 0 &&
            !latest.processed && ['delivered', 'read'].includes(latest.delivery_state), 'Dispatch failure cannot be retried safely')
          await retryGoDispatch(lead, ask, latest, recovery)
          return
        }
        return codexTask(lead, ask.message_seq, known)
      }, liveWait)
      known.push(task.task_id)
      tasks.push(task)
    }
    return tasks
  }
  const review = async (task, conflictRepair = false) => {
    const todo = await poll('pinned approval on the current todo', () => {
      if (conflictRepair) {
        const delivery = latestDelivery(task)
        if (delivery?.state === 'blocked' && JSON.parse(delivery.record).BlockedCode === 'review_failed') {
          report.error = 'conflict_repair_review_failed'
          throw new Error('Independent review rejected the conflict repair; no approval was submitted')
        }
      }
      const pending = deliveryTodo(task, 'needs_review')
      return pending?.approved === 1 && pending
    }, liveWait)
    const observed = sqlite(`SELECT a.verify, json_extract(a.result,'$.verify_exit') AS status,
        json_extract(m.record,'$.TargetRef') AS target_ref
      FROM auto_work a JOIN bot_merge_entries m ON m.task_id=a.id AND m.candidate_rev=${todo.candidate_rev}
      WHERE a.id=${literal(task.task_id)}`)[0]
    assert.equal(observed?.verify.trim(), 'go test ./...')
    assert.equal(observed?.status, 0, `Guest acceptance did not pass for ${task.task_id}`)
    assert.equal(observed?.target_ref, 'refs/heads/dev')
    return todo
  }
  const identify = (tasks, path, content) => {
    const task = tasks.find(task => {
      const candidate = JSON.parse(latestDelivery(task).record)
      try { return git('show', `${candidate.CandidateOID}:${path}`).includes(content) }
      catch { return false }
    })
    assert(task, `No verified candidate has the expected content in ${path}`)
    return task
  }
  const action = async (task, todo, label, endpoint, confirm = false) => {
    await todoRail()
    const row = rowBy('bot-row', todo.id)
    const button = row.getByRole('button', { name: label, exact: true })
    await button.waitFor({ timeout: liveWait })
    report.last_delivery_action = { label, candidate_rev: todo.candidate_rev }
    const selection = endpoint === 'merge' ? await openApproval(task, button) : undefined
    if (confirm) await button.click()
    const [response] = await Promise.all([
      page.waitForResponse(r => new URL(r.url()).pathname === `/api/v1/auto-tasks/${task.task_id}/${endpoint}` && r.request().method() === 'POST' && r.status() !== 401),
      (confirm || selection ? openDialog().getByRole('button', { name: label, exact: true }) : button).click(),
    ])
    report.last_delivery_action.http_status = response.status()
    assert.equal(response.status(), 202, `${label} did not enter the delivery queue`)
    assert.equal(response.request().postDataJSON().candidate_rev, todo.candidate_rev)
    if (selection) { checkApproval(response, selection); await page.keyboard.press('Escape') }
    if (confirm || selection) await page.getByRole('dialog').waitFor({ state: 'detached' })
    return response.json()
  }
  const merge = async (task, todo) => {
    const { approval_id: approvalId } = await action(task, todo, '合并', 'merge')
    assert(approvalId, 'merge response did not identify an approval')
    return poll('pinned approval consumed and merge persisted', () => sqlite(`SELECT m.task_id,m.candidate_rev,m.state,p.id AS approval_id
      FROM bot_merge_entries m JOIN bot_merge_approvals p ON p.task_id=m.task_id AND p.candidate_rev=m.candidate_rev
      WHERE m.task_id=${literal(task.task_id)} AND m.candidate_rev=${todo.candidate_rev}
        AND m.state='merged' AND p.id=${literal(approvalId)} AND p.consumed_by<>''`)[0], liveWait)
  }

  if (restartOnly) {
    steps.go_restart_fixture = { head: goHead(), seeded_combined_help: true }
    return goTodoRestartTail({ steps, lead, dispatch, review, action })
  }

  stage = 'Go CLI: independent Codex copies in parallel'
  const baseline = goHead()
  assert.equal(git('branch', '--show-current').trim(), 'dev')
  const independent = await dispatch('请立即并行委派两个独立的 Codex 任务，都从当前 dev 开始。任务 A 只改 main.go：给 add 命令加 new 别名。任务 B 只改 main_test.go：加 TestInvalidCommand 验证未知子命令返回 usage()。各自跑 go test ./...，保留成果等我合并，不要自己改项目或合并。', 2)
  const [parallel] = await poll('two independent leases active simultaneously', () => {
    const leases = sqlite(`SELECT count(DISTINCT task_id) AS active_tasks FROM bot_work_leases
      WHERE task_id IN (${independent.map(task => literal(task.task_id)).join(',')}) AND state<>'released'`)
    return leases[0].active_tasks === independent.length && leases
  }, liveWait)
  steps.go_parallel = { tasks: independent.map(task => task.task_id), ...parallel, baseline }
  const running = page.getByRole('complementary', { name: '团队' }).locator('.bc-slots').first().locator('.bc-slot.bc-card').filter({ hasText: /Codex/i })
  await pairedShots('go-01-parallel', running.nth(1))
  await Promise.all(independent.map(review))
  const images = (await readdir(join(home, 'toolchains'))).filter(name => name.endsWith('.img'))
  assert.equal(images.length, 1, 'Only the declared Go image should be cached')
  assert.match(images[0], /^go-1\.27\.4-[0-9a-f]{12}\.img$/)
  steps.go_toolchains = images
  const alias = identify(independent, 'main.go', '"new"')
  const tests = identify(independent, 'main_test.go', 'TestInvalidCommand')
  assert.notEqual(alias.task_id, tests.task_id)
  assert.equal(goHead(), baseline)
  for (const task of [alias, tests]) assert.equal(JSON.parse(latestDelivery(task).record).SourceBaseOID, baseline)
  const pendingTests = await review(tests)
  const pendingAlias = await review(alias)
  const aliasRecord = JSON.parse(latestDelivery(alias).record)
  const [added, removed] = git('diff', '--no-ext-diff', '--no-textconv', '--numstat', baseline, aliasRecord.CandidateOID, '--', 'main.go').trim().split('\t')
  assert(/^\d+$/.test(added) && /^\d+$/.test(removed))
  const countLine = rowBy('task-card', alias.task_id).locator('.bc-file-count')
  await pairedShots('go-01-exact-line-count', countLine.getByText(`+${added} −${removed}`, { exact: true }))
  steps.go_parallel.exact_line_counts = { added: Number(added), removed: Number(removed) }
  const waiting = '[data-task-category="等你处理"]'
  const aliasSlot = rowBy('task-slot', alias.task_id)
  await rowBy('task-card', alias.task_id).locator(waiting).waitFor()
  await rowBy('bot-row', lead.id).locator(waiting).waitFor()
  await aliasSlot.locator(waiting).waitFor()
  await aliasSlot.click()
  await page.locator('.bc-chat-header .bc-thread-phase').locator(waiting).waitFor()
  steps.go_parallel.owner_status_surfaces = ['card', 'conversation_list', 'team_slot', 'thread_capsule']
  await openConversation(lead.id)
  await todoRail()
  for (const theme of ['light', 'dark']) {
    await setAppearance(theme)
    await rowBy('bot-row', pendingAlias.id).getByRole('button', { name: '查看改动', exact: true }).click()
    const dialog = openDialog()
    await dialog.getByRole('button', { name: '审查', exact: true, pressed: true }).waitFor()
    await dialog.getByRole('status').and(dialog.getByText('审查已通过，等你确认合并', { exact: true })).waitFor()
    await dialog.getByText('验证退出码：0', { exact: true }).waitFor()
    await shot(`go-01-review-${theme}`)
    await dialog.getByRole('button', { name: '关闭', exact: true }).click()
    await page.getByRole('dialog').waitFor({ state: 'detached' })
  }
  const mergedAlias = await merge(alias, pendingAlias)
  Object.assign(steps.go_parallel, { first_merge: mergedAlias, head: goHead() })

  stage = 'Go CLI: stale dev pin requires requeue through the todo'
  await action(tests, pendingTests, '合并', 'merge')
  const moved = await waitDeliveryTodo(tests, 'ref_moved')
  await pairedShots('go-02-ref-moved', rowBy('bot-row', moved.id).getByRole('button', { name: '重排', exact: true }))
  const { seq: requeueSeq } = await action(tests, moved, '重排', 'delivery-action')
  assert(Number.isSafeInteger(requeueSeq) && requeueSeq > 0)
  const rebased = await review(tests)
  const retargeted = JSON.parse(latestDelivery(tests).record)
  assert.equal(retargeted.ExpectedTargetOID, goHead())
  assert.notEqual(retargeted.ExpectedTargetOID, baseline)
  const mergedTests = await merge(tests, rebased)
  assert.match(git('show', 'dev:main.go'), /"new"/)
  assert.match(git('show', 'dev:main_test.go'), /TestInvalidCommand/)
  steps.go_requeued = { merge: mergedTests, requeue_seq: requeueSeq, stale_rev: moved.candidate_rev,
    new_target: retargeted.ExpectedTargetOID, head: goHead() }
  await openConversation(lead.id)
  await pairedShots('go-03-independent-merged', rowBy('task-card', tests.task_id).getByText('完成 · 已合并', { exact: true }))
  await rowBy('bot-row', lead.id).locator('[data-task-category]').waitFor({ state: 'detached' })
  steps.go_requeued.completed_list_is_quiet = true

  stage = 'Go CLI: overlapping usage() changes and conflict recovery'
  const conflictBase = goHead()
  const competing = await dispatch('请并行委派两个新的 Codex 任务，各从当前 dev 出发。两个 delegate 调用都请把 scope.paths 精确填为 ["main.go"]。两份任务都只改 main.go 中同一行 usage() 返回值：A 改为 "usage: todo add|new <text>"，B 改为 "Usage: todo add <text>"。两份都跑 go test ./... 并保留成果给我审查。不要串行、不要自动合并。遇到冲突时等待我的按钮操作，之后按界面上的『交给负责人解决』处理，最终把 usage() 返回值改为 "Usage: todo add|new <text>"。', 2)
  const [lo, hi] = competing.map(task => task.task_id).sort()
  const scopes = sqlite(`SELECT a.id AS task_id,json_extract(d.scope,'$.paths') AS paths
    FROM auto_work a JOIN bot_delegations d ON d.id=a.delegation_id
    WHERE a.id IN (${literal(lo)},${literal(hi)}) ORDER BY a.id`)
  assert.deepEqual(scopes.map(scope => [scope.task_id, JSON.parse(scope.paths)]), [[lo, ['main.go']], [hi, ['main.go']]])
  const warning = await poll('declared main.go overlap for both usage changes', () => sqlite(`SELECT id,kind FROM bot_scope_warnings
    WHERE task_lo=${literal(lo)} AND task_hi=${literal(hi)} AND active=1 AND kind='declared_overlap'
      AND json_array_length(record,'$.Paths')=1 AND json_extract(record,'$.Paths[0]')='main.go'`)[0], liveWait)
  steps.go_conflict = { warning, declared_main_go: true }
  await pairedShots('go-04-conflict-warning', page.locator('.bc-work-warning').filter({ hasText: /main\.go · .* ↔ / }).first())
  await Promise.all(competing.map(review))
  const lower = identify(competing, 'main.go', 'usage: todo add|new <text>')
  const upper = identify(competing, 'main.go', 'Usage: todo add <text>')
  const pendingConflict = await review(upper)
  assert.equal(JSON.parse(latestDelivery(upper).record).ExpectedTargetOID, conflictBase)
  await merge(lower, await review(lower))
  const target = goHead()
  assert.notEqual(target, conflictBase)
  await action(upper, pendingConflict, '合并', 'merge')
  // Git preflight can find the conflict before the queue compares the old pin.
  const outcome = await poll('stale approval outcome for overlapping candidate', () => {
    const moved = deliveryTodo(upper, 'ref_moved')
    if (moved) return { reason: 'ref_moved', todo: moved }
    const conflict = deliveryTodo(upper, 'conflict')
    if (conflict) return { reason: 'conflict', todo: conflict }
  }, liveWait)
  steps.go_conflict.initial_outcome = outcome.reason
  if (outcome.reason === 'ref_moved') {
    const { seq } = await action(upper, outcome.todo, '重排', 'delivery-action')
    assert(Number.isSafeInteger(seq) && seq > 0)
    steps.go_conflict.requeue_seq = seq
  }
  const conflict = outcome.reason === 'conflict' ? outcome.todo : await waitDeliveryTodo(upper, 'conflict')
  assert.equal(goHead(), target)
  const conflictRow = rowBy('bot-row', conflict.id)
  await pairedShots('go-05-conflict-todo', conflictRow.getByRole('button', { name: '交给负责人解决', exact: true }))
  steps.go_actions_layout = await conflictRow.locator('.bc-todo-actions').evaluate(actions => {
    const buttons = [...actions.querySelectorAll('button')]
    return { heights: buttons.map(button => button.getBoundingClientRect().height), gap: getComputedStyle(actions).gap,
      primary: buttons.filter(button => button.classList.contains('bc-primary')).length }
  })
  assert.deepEqual(steps.go_actions_layout, { heights: [24, 24, 24], gap: '8px', primary: 1 })
  for (const theme of ['light', 'dark']) {
    await setAppearance(theme)
    const pathsButton = conflictRow.getByRole('button', { name: '查看冲突', exact: true })
    await pathsButton.click()
    const paths = page.getByRole('list', { name: '文件路径' })
    await waitInView(paths.getByText('main.go', { exact: true }))
    await shot(`go-05-conflict-paths-${theme}`)
    await page.keyboard.press('Escape')
    await paths.waitFor({ state: 'detached' })
  }
  const originalBranch = JSON.parse(latestDelivery(upper).record).BranchRef
  const originalHead = git('rev-parse', originalBranch).trim()
  const beforeRepair = taskState(upper.task_id)
  assert.equal(beforeRepair.state, 'done')
  const { task_id: followId, seq: linkSeq } = await action(upper, conflict, '交给负责人解决', 'delivery-action')
  assert(followId && followId !== upper.task_id)
  assert(Number.isSafeInteger(linkSeq) && linkSeq > 0)
  const link = sqlite(`SELECT seq,task_id,json_extract(payload,'$.followup_task_id') AS follow_task_id,
      json_extract(payload,'$.candidate_rev') AS candidate_rev
    FROM events WHERE seq=${linkSeq} AND type='bot.agent.merge.owner_action' AND actor='user'
      AND json_extract(payload,'$.action')='resolve_conflict'`)[0]
  assert.deepEqual(link, { seq: linkSeq, task_id: upper.task_id, follow_task_id: followId, candidate_rev: conflict.candidate_rev })
  const handoff = sqlite(`SELECT instr(goal, 'Usage: todo add|new <text>')>0 AS has_combined_requirement
    FROM auto_work WHERE id=${literal(followId)}`)[0]
  assert.equal(handoff?.has_combined_requirement, 1, 'The persisted repair brief must contain the exact combined user requirement')
  Object.assign(steps.go_conflict, { link, original_branch: originalBranch, original_head: originalHead, handoff_combined_requirement: true })
  known.push(followId)
  const followTask = { task_id: followId }
  await openConversation(lead.id)
  const card = rowBy('task-card', upper.task_id)
  const repairProgress = card.getByText('进行中 · 解决冲突', { exact: true })
  await pairedShots('go-06-conflict-in-progress', repairProgress)
  assert.equal(await card.count(), 1)
  assert.equal(await rowBy('task-card', followId).count(), 0)
  const resolved = await review(followTask, true)
  const repairCandidate = JSON.parse(latestDelivery(followTask).record)
  const verdict = sqlite(`SELECT json_extract(payload,'$.independent_ok') AS passed,
      json_extract(payload,'$.require_independent') AS required
    FROM events WHERE seq=${repairCandidate.ReviewSeq} AND task_id=${literal(followId)} AND type='task.reviewed'`)[0]
  assert.deepEqual(verdict, { passed: 1, required: 1 }, 'Conflict repair must have a positive independent review before approval')
  assert.match(git('show', `${repairCandidate.CandidateOID}:main.go`), /^\s*return "Usage: todo add\|new <text>"\s*$/m)
  assert.deepEqual(taskState(upper.task_id), beforeRepair)
  await pairedShots('go-06-conflict-review', card.getByText(/^等你处理 · (等待审查|审查已通过)/))
  const resolutionMerge = await merge(followTask, resolved)
  const superseded = await poll('original candidate superseded', () => sqlite(`SELECT state FROM bot_merge_entries
    WHERE task_id=${literal(upper.task_id)} AND candidate_rev=${conflict.candidate_rev} AND state='superseded'`)[0], liveWait)
  assert.deepEqual(taskState(upper.task_id), beforeRepair)
  assert.equal(git('rev-parse', originalBranch).trim(), originalHead)
  assert.match(git('show', 'dev:main.go'), /Usage: todo add\|new <text>/)
  Object.assign(steps.go_conflict, { merge: resolutionMerge, original_delivery_state: superseded.state,
    original_branch_unchanged: true, resolution_present: true, head: goHead() })
  await openConversation(lead.id)
  await pairedShots('go-06-conflict-resolved', card.getByText('完成 · 已合并', { exact: true }))
  assert.equal(await card.count(), 1)
  assert.equal(await rowBy('task-card', followId).count(), 0)
  for (const theme of ['light', 'dark']) {
    await setAppearance(theme)
    await card.getByRole('button', { name: '详情', exact: true }).click()
    const dialog = openDialog()
    const linked = dialog.getByRole('region', { name: '冲突处理关联任务' })
    await waitInView(linked.getByText('已被取代', { exact: false }))
    const details = await linked.innerText()
    for (const value of [upper.task_id, followId, originalBranch]) assert(details.includes(value))
    await shot(`go-06-conflict-details-${theme}`)
    await dialog.getByRole('button', { name: '关闭', exact: true }).click()
    await page.getByRole('dialog').waitFor({ state: 'detached' })
  }

  await goTodoRestartTail({ steps, lead, dispatch, review, action })
  await goTodoVerifyHandoff(steps, lead)
}

async function goTodoVerifyHandoff(steps, lead) {
  stage = 'Go CLI: supervisor handoff receives a substantive lead reply'
  const supervisor = sqlite("SELECT id FROM conversations WHERE bot_id='sup' AND kind='main'")[0]
  assert(supervisor)
  const snapshot = async () => ({ head: goHead(), status: git('status', '--porcelain'),
    files: await Promise.all(git('ls-files', '--cached', '--others', '-z').split('\0').filter(Boolean).sort()
      .map(async path => [path, createHash('sha256').update(await readFile(join(project, path))).digest('hex')])),
    tasks: sqlite('SELECT count(*) AS n FROM auto_work')[0].n,
  })
  const before = await snapshot()
  assert(!before.files.some(([path]) => path === 'hello.txt'), 'Relay fixture must not already contain hello.txt')
  await setAppearance('light')
  await openConversation(supervisor.id)
  const request = await sendChat(supervisor.id, '请把这句话转给 test-project 的负责人：请回复确认 hello.txt 已合并。不需要修改文件。')
  const original = rowBy('locate', request.id)
  const pending = original.locator('.bc-relay[data-receipt-state="relayed"]')
  const replied = original.locator('.bc-relay[data-receipt-state="replied"]')
  const proof = steps.go_handoff = { request_id: request.id, pending_themes: [], pending_captured_before_reply: false }
  const handoff = await poll('durable supervisor handoff copy', () => {
    const copy = findHandoff(sqlite, lead.id, request.id)
    if (copy) return copy
    const attempts = chatEvidence(sqlite, request.id).filter(row => row.kind === 'request')
    assert(!['blocked', 'stopped', 'done'].includes(attempts.at(-1)?.turn_state), 'Supervisor turn ended without transferring the message')
  }, liveWait)
  proof.handoff_id = handoff.id
  const linkedReply = () => findLeadReply(sqlite, lead, handoff)
  await pending.or(replied).or(original.locator('[data-receipt-state="model_failed"]')).waitFor({ timeout: liveWait })
  if (await pending.isVisible() && !linkedReply()) {
    proof.pending_captured_before_reply = true
    for (const theme of ['light', 'dark']) {
      if (theme === 'dark') await setAppearance(theme)
      if (!(await pending.isVisible()) || linkedReply()) break
      const path = join(evidence, `go-10-handoff-pending-${theme}.png`)
      // Screenshot only a genuine, still-visible pending receipt. A fast reply
      // can detach it while the theme switches; never hold the model response.
      try {
        assert.match(await pending.innerText({ timeout: 500 }), /已转给\s+\S/u)
        await pending.screenshot({ path, timeout: 1000 })
        if (!linkedReply()) proof.pending_themes.push(theme)
      } catch (error) {
        if (!linkedReply() || error.name !== 'TimeoutError') throw error
      }
    }
  }
  const reply = await poll('substantive linked reply by the lead', () => {
    const rows = chatEvidence(sqlite, request.id).filter(row => row.kind === 'handoff')
    assert.notEqual(rows.at(-1)?.turn_state, 'blocked', 'Relay stopped on a failed lead turn')
    return linkedReply()
  }, liveWait)
  Object.assign(proof, reply)
  const answer = sqlite(`SELECT content FROM messages WHERE id=${literal(reply.reply_id)}`)[0]?.content?.trim()
  assert(answer && honestUnverifiedRelay(answer), 'The lead must answer honestly that the merge was not verified')
  await poll('supervisor turn has finished', () => chatEvidence(sqlite, request.id).some(row => row.kind === 'request' && row.turn_state === 'done'), liveWait)
  const echoes = sqlite(`SELECT id FROM bot_messages WHERE conversation_id=${literal(supervisor.id)}
    AND sender='bot:sup' AND origin='bot' AND kind='chat' AND message_seq>${request.message_seq}`)
  assert.deepEqual(echoes, [], 'Supervisor emitted a separate reply instead of just relaying the instruction')
  stage = 'Go CLI: show the linked lead reply on the original supervisor message'
  const summary = replied.locator('.bc-relay-reply')
  await summary.waitFor()
  const visibleSummary = (await summary.innerText()).trim()
  assert(visibleSummary && answer.replace(/\s+/gu, ' ').startsWith(visibleSummary.replace(/…$/u, '')), 'Relay summary does not describe the linked answer')
  const jump = replied.getByRole('button', { name: /\S\s+已回复/u })
  await pairedShots('go-10-handoff-replied', jump)
  for (const theme of ['light', 'dark']) {
    await setAppearance(theme)
    await page.setViewportSize({ width: 390, height: 844 })
    await waitInView(jump)
    assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), 'Mobile relay view scrolls horizontally')
    await shot(`go-10-handoff-mobile-${theme}`)
    await page.setViewportSize({ width: 1440, height: 900 })
  }
  await jump.click()
  const answerRow = rowBy('locate', reply.reply_id)
  // Check the jump immediately; the visual highlight intentionally expires.
  await answerRow.and(page.locator('.bc-located')).waitFor({ timeout: 5000 })
  assert.deepEqual(await snapshot(), before, 'Relay dispatched work or changed the fixture')
  Object.assign(proof, { honest_unverified_answer: true, no_supervisor_echo: true, unchanged: true, jumped_to_linked_answer: true })
  await pairedShots('go-10-handoff-answer', answerRow)
  assert.deepEqual(proof.pending_themes, ['light', 'dark'], 'Pending relay receipt was not captured in both themes before the lead replied')
}

async function goTodoRestartTail({ steps, lead, dispatch, review, action }) {
  stage = 'Go CLI: wait for an executing Codex turn before restart'
  const [resumed] = await dispatch('请委派一个新的 Codex 任务，在 main_test.go 中测试空输入显示 usage()，go test ./... 后交付。等我决定是否合并。')
  await pairedShots('go-07-before-restart', rowBy('task-card', resumed.task_id))
  const session = () => sqlite(`SELECT s.id AS agent_id,s.copy_id,a.state,
      json_extract(s.record,'$.RuntimeEpoch') AS runtime_epoch,json_extract(s.record,'$.SessionIncarnation') AS incarnation
    FROM auto_work a JOIN bot_agent_sessions s ON s.task_id=a.id WHERE a.id=${literal(resumed.task_id)}`)[0]
  const before = await poll('Codex has started an active execution turn', () => {
    const active = activeAgentExecution(sqlite, resumed.task_id)
    if (active) return active
    if (taskState(resumed.task_id)?.state === 'done') {
      report.error = 'restart_task_finished_before_trigger'
      throw new Error('Task finished before an in-flight restart could be triggered')
    }
  }, liveWait)
  steps.go_restart = { task_id: resumed.task_id, leases_before: before.leases, before }
  stage = 'Go CLI: shut down and read the checkpointed workspace'
  await stop()
  const stopped = session()
  assert(stopped && stopped.state !== 'done', 'Task finished before restart or disappeared')
  assert.equal(stopped.agent_id, before.agent_id)
  assert.equal(stopped.copy_id, before.copy_id)
  steps.go_restart.state_while_stopped = stopped.state
  stage = 'Go CLI: reopen the conversation after restarting desktop'
  await start()
  await openConversation(lead.id)
  // A Playwright locator belongs to its original page; start() opens a new one.
  const resumedCard = rowBy('task-card', resumed.task_id)
  stage = 'Go CLI: observe recovery of the original Codex task'
  const recoveredIdentity = await poll('same agent and copy recovered in a new runtime epoch', () => {
    const ref = session()
    if (!ref) return
    assert.equal(ref.agent_id, before.agent_id)
    assert.equal(ref.copy_id, before.copy_id)
    if (ref.runtime_epoch > before.runtime_epoch && ref.incarnation >= before.incarnation) return ref
  }, liveWait)
  steps.go_restart.recovered_identity = recoveredIdentity
  stage = 'Go CLI: capture restarted task on the new page'
  await pairedShots('go-08-restarted', resumedCard)
  stage = 'Go CLI: await review of the recovered candidate'
  const recovered = await review(resumed)
  const candidate = JSON.parse(latestDelivery(resumed).record)
  const verdict = sqlite(`SELECT json_extract(payload,'$.independent_ok') AS passed,
      json_extract(payload,'$.verified') AS verified FROM events
    WHERE seq=${candidate.ReviewSeq} AND task_id=${literal(resumed.task_id)} AND type='task.reviewed'`)[0]
  steps.go_restart.review = { seq: candidate.ReviewSeq, ...verdict }
  await pairedShots('go-08-recovered-review', resumedCard.getByText('等你处理 · 审查已通过，等你确认合并', { exact: true }))
  if (verdict?.passed !== 1 || verdict?.verified !== 1) {
    report.error = 'recovered_candidate_review_not_passed'
    throw new Error('Recovered candidate did not pass independent review and verification')
  }
  const after = session()
  assert.equal(after?.agent_id, before.agent_id)
  assert.equal(after.copy_id, before.copy_id)
  assert(after.runtime_epoch >= recoveredIdentity.runtime_epoch && after.incarnation >= recoveredIdentity.incarnation)
  steps.go_restart.after = after
  stage = 'Go CLI: confirm discard of the recovered candidate'
  const beforeDiscard = goHead()
  const branch = JSON.parse(latestDelivery(resumed).record).BranchRef
  assert(branch, 'Candidate has no branch to retain')
  const branchHead = git('rev-parse', branch).trim()
  await todoRail()
  for (const theme of ['light', 'dark']) {
    await setAppearance(theme)
    await rowBy('bot-row', recovered.id).getByRole('button', { name: '丢弃', exact: true }).click()
    const dialog = openDialog()
    await dialog.getByText('这次成果不会合并，候选分支会保留。', { exact: true }).waitFor()
    await shot(`go-09-confirm-discard-${theme}`)
    await dialog.getByRole('button', { name: '取消', exact: true }).click()
    await page.getByRole('dialog').waitFor({ state: 'detached' })
  }
  const { seq: discardSeq } = await action(resumed, recovered, '丢弃', 'delivery-action', true)
  assert(Number.isSafeInteger(discardSeq) && discardSeq > 0)
  const discarded = await poll('pinned discard persisted and matching todo closed', () => sqlite(`SELECT m.state,t.closed_at>0 AS todo_closed
    FROM bot_merge_entries m JOIN bot_todos t ON t.source_id=m.task_id AND t.id=${literal(recovered.id)}
    WHERE m.task_id=${literal(resumed.task_id)} AND m.candidate_rev=${recovered.candidate_rev}
      AND m.state='rejected' AND t.closed_at>0`)[0], liveWait)
  assert.equal(goHead(), beforeDiscard)
  assert.equal(git('rev-parse', branch).trim(), branchHead)
  Object.assign(steps.go_restart, { ...discarded, discard_seq: discardSeq, candidate_rev: recovered.candidate_rev,
    retained_branch: branch, branch_head: branchHead, dev_unchanged: true, final_dev: goHead() })
  await openConversation(lead.id)
  const discardStatus = resumedCard.getByText('完成 · 已丢弃', { exact: true })
  await pairedShots('go-09-discarded', discardStatus)
  stage = 'Go CLI: verify the narrow view in both themes'
  for (const theme of ['light', 'dark']) {
    await setAppearance(theme)
    await page.setViewportSize({ width: 390, height: 844 })
    await waitInView(discardStatus)
    assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), 'Mobile view scrolls horizontally')
    await shot(`go-09-mobile-${theme}`)
    await page.setViewportSize({ width: 1440, height: 900 })
  }
  const files = git('ls-tree', '-r', '--name-only', 'dev').trim().split('\n')
  assert(files.length >= 3 && files.length <= 5)
  assert.equal(git('branch', '--show-current').trim(), 'dev')
  assert.equal(git('status', '--porcelain').trim(), '')
  stage = 'Go CLI: check exact help, tests, and persisted alias'
  const go = (...args) => execFileSync('go', args, { cwd: project, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'],
    env: { ...env, PATH: process.env.PATH, GOTOOLCHAIN: 'local', GOPROXY: 'off' } })
  go('test', './...')
  const help = 'Usage: todo add|new <text>'
  assert.equal(go('run', '.'), `${help}\n`)
  assert.equal(go('run', '.', 'new', 'buy milk'), 'buy milk\n')
  assert.equal(go('run', '.', 'list'), 'buy milk\n')
  steps.go_cli = { file_count: files.length, go_test_exit: 0, help, alias_persisted: true }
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
  if (goTodo) await seedGoTodo()
  if (kv) {
    git('branch', '-m', 'dev')
    await mkdir(peerProject, { mode: 0o700 })
    gitAt(peerProject, 'init', '--quiet', '--initial-branch=dev')
    gitAt(peerProject, '-c', 'user.name=Sous E2E', '-c', 'user.email=sous-e2e@example.invalid', 'commit', '--quiet', '--allow-empty', '-m', 'E2E peer fixture')
    if (kvLive) modelConfig = await startModelMeter()
    else {
      kvModel = await startKVModel({ ...kvQueries(sqlite, literal),
        handoff: active => {
          const id = kvQueries(sqlite, literal).userMessage(active)
          if (id) return findHandoff(sqlite, active.recipient.id, id)
        },
      })
      modelMeter = kvModel.server
      modelConfig = kvModel.config
    }
  }
  if (full) {
    await writeFile(join(project, 'go.mod'), 'module example.invalid/wordcount\n\ngo 1.27\n')
    git('checkout', '--quiet', '-b', 'dev')
    git('add', 'go.mod')
    git('-c', 'user.name=Sous E2E', '-c', 'user.email=sous-e2e@example.invalid', 'commit', '--quiet', '-m', 'go module')
  }
  if (goTodo) {
    stage = 'Go CLI: model preflight before desktop launch'
    modelConfig = await startModelMeter()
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
    const lead = await openProject()
    const [counts] = sqlite("SELECT (SELECT count(*) FROM bot_messages WHERE origin='user') AS user_messages, (SELECT count(*) FROM bot_turns) AS turns")
    assert.equal(counts.user_messages, 0)
    assert.equal(counts.turns, 0)
    report.steps.no_model = counts
    if (timelineOnly) {
      stage = 'timeline: seed messages through the composer without a model'
      for (let n = 1; n <= 8; n++) {
        const message = await sendChat(lead.id, `${n}. ${'这是一条用于验证时间线滚动的本地消息。\n'.repeat(8)}`)
        await rowBy('locate', message.id).waitFor()
      }
      await verifyBackToLatest()
      assert.equal(sqlite('SELECT count(*) AS n FROM bot_turns')[0].n, 0)
    }
    await verifyAppearance()
    if (timelineOnly) {
      stage = 'timeline: verify the checkpointed database across a desktop restart'
      const countMessages = () => sqlite(`SELECT count(*) AS n FROM bot_messages WHERE origin='user' AND conversation_id=${literal(lead.id)}`)[0].n
      const before = countMessages()
      assert(before >= 8)
      const messageId = sqlite(`SELECT id FROM bot_messages WHERE origin='user' AND conversation_id=${literal(lead.id)} ORDER BY message_seq DESC LIMIT 1`)[0]?.id
      assert(messageId)
      const oldLocator = rowBy('locate', messageId)
      await waitInView(oldLocator)
      await stop()
      assert.equal(countMessages(), before)
      await start()
      const skipModel = page.getByRole('button', { name: '稍后再选，先看看', exact: true })
      await skipModel.or(navTab('消息')).first().waitFor()
      if (await skipModel.isVisible()) await skipModel.click()
      await openConversation(lead.id)
      await assert.rejects(() => waitInView(oldLocator), /has been closed/)
      await pairedShots('timeline-restarted', rowBy('locate', messageId))
      assert.equal(countMessages(), before)
      assert.equal(sqlite('SELECT count(*) AS n FROM bot_turns')[0].n, 0)
      report.steps.timeline_restart = { user_messages: before, upstream_model_turns: 0, stale_locator_rejected: true, new_page_captured: true }
    }
  } else if (kv) {
    const scenario = runKVProject({ sqlite, git, env, project, peerProject, evidence, poll, rowBy, navTab, todoRail, openDialog,
      openConversation, sendChat, configureModel, openProject, literal, findHandoff, findLeadReply, chatEvidence,
      latestDelivery, deliveryTodo, openApproval, checkApproval, verifySignature, start, stop, shot, setAppearance, setStage: label => { stage = label },
      model: kvModel, report, page: () => page, peerGit: (...args) => gitAt(peerProject, ...args),
      prepareToolchain: async () => {
        if (process.env.OOB_KV_GO_CACHE) {
          // Reuse only a trusted, prebuilt image from another completed run.
          // Sous still verifies the pinned record and actual image before mount.
          const source = await realpath(process.env.OOB_KV_GO_CACHE)
          const dest = join(home, 'toolchains')
          await mkdir(dest, { mode: 0o700, recursive: true })
          for (const name of ['go-1.27.4-3392582988a2.img', 'go-1.27.4-3392582988a2.img.sha256']) {
            const input = join(source, name)
            assert((await lstat(input)).isFile(), 'Expected trusted regular cache files')
            await copyFile(input, join(dest, name), fsConstants.COPYFILE_EXCL | fsConstants.COPYFILE_FICLONE)
          }
        }
        await mkdir(join(project, '.sous'), { mode: 0o700 })
        await writeFile(join(project, '.sous/toolchains'), kvToolchain, { mode: 0o600, flag: 'wx' })
        git('add', '--', '.sous/toolchains')
        git('-c', 'user.name=Sous E2E', '-c', 'user.email=sous-e2e@example.invalid', 'commit', '--quiet', '-m', 'Declare fixture Go toolchain')
      },
      get: path => context.request.get(new URL(path, origin).href, { maxRedirects: 0, timeout: 5000 }),
      copyReady: (agent, epoch) => {
        assert(/^[A-Za-z0-9_-]+$/u.test(agent) && Number.isSafeInteger(epoch) && epoch > 0)
        return lstat(join(home, 'agent-runs', `${agent}-${epoch}-launch`, 'copy-ready.json'))
          .then(result => result.isFile(), error => { if (error.code !== 'ENOENT') throw error; return false })
      },
      post: (path, data) => page.evaluate(async ({ path, data }) => {
        const prefix = 'sous_csrf='
        const csrf = document.cookie.split(/;\s*/u).find(cookie => cookie.startsWith(prefix))?.slice(prefix.length) ?? ''
        const response = await fetch(path, { method: 'POST', headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf },
          body: JSON.stringify(data), redirect: 'error' })
        return response.status
      }, { path, data }),
    })
    if (kvLive) {
      const stopped = new Promise((_, reject) => upstreamStop.signal.addEventListener('abort', () => reject(upstreamStop.signal.reason), { once: true }))
      await Promise.race([scenario, stopped])
    } else await scenario
    if (kvModel) assert.equal(kvModel.counts().unexpected_requests, 0, 'Unexpected scripted model requests')
  } else if (goTodo) {
    if (stopOnUpstreamFailure) {
      const stopped = new Promise((_, reject) => {
        upstreamStop.signal.addEventListener('abort', () => reject(upstreamStop.signal.reason), { once: true })
      })
      await Promise.race([goTodoLoop(), stopped])
    } else {
      await goTodoLoop()
    }
  } else if (full) {
    await fullLoop()
  } else {
    await liveLoop()
  }
  report.ok = true
} catch (error) {
  report.ok = false
  report.failed_stage = stage
  // Live errors and visible failure details can contain arbitrary upstream text.
  report.error ??= dry ? error.message : failureKind(error)
  if (!dry && lastChatId) {
    try { report.failure_chat = chatEvidence(sqlite, lastChatId) }
    catch { report.failure_chat_unavailable = true }
    if (goTodo && stopOnUpstreamFailure && report.failure_chat && !upstreamStop.signal.aborted) {
      try { await captureNon5xxModelFailure(lastChatId, report.failure_chat) }
      catch (error) {
        if (!upstreamStop.signal.aborted) report.model_failure_receipt = { ...report.model_failure_receipt, coverage: 'capture_failed', error: failureKind(error) }
      }
    }
  }
  if (!dry && report.steps.project) {
    try {
      report.failure_db = {
        tasks: sqlite(`SELECT id,state FROM auto_work WHERE project_id=${literal(report.steps.project.project_id)} ORDER BY first_seq,id`)
          .map(task => ({ ...task, state: knownLabel(task.state, ['queued', 'running', 'interrupted', 'awaiting_confirm', 'blocked', 'failed', 'cancelled', 'dropped', 'done']) })),
        open_todos: sqlite(`SELECT kind,count(*) AS count FROM bot_todos WHERE closed_at=0 GROUP BY kind ORDER BY kind`),
      }
    } catch { report.failure_db_unavailable = true }
  }
  if (dry && page) await shot('blocked').catch(() => {})
  if (kv && !kvLive && page) {
    // Only local fixture output. Reduce Playwright detail to one safe line.
    const firstLine = String(error.message).split('\n')[0]
    if (safeEvidenceText(firstLine, evidenceForbidden) && !firstLine.includes(state)) report.fixture_error = firstLine
    await shot('kv-blocked').catch(() => {})
  }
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
  if (!dry && !kv && !report.ok) {
    try { report.diagnostics = await collectDiagnostics() }
    catch { report.diagnostics_unavailable = true }
  }
  if (modelMeter) {
    await new Promise(resolve => { modelMeter.close(resolve); modelMeter.closeAllConnections() })
  }
  if (report.model_http) {
    for (const [route, upstream] of Object.entries(report.model_http.upstream)) {
      const accounted = [...Object.values(upstream.status), ...Object.values(upstream.without_status)].reduce((sum, n) => sum + n, 0)
      if (accounted !== report.model_http[route]) {
        report.ok = false
        report.error ??= 'model_http_accounting_mismatch'
      }
    }
  }
  if (goTodo && stopOnUpstreamFailure) report.model_failure_receipt ??= { coverage: 'offline_only' }
  if (!report.ok && recentResponseRequests.length) {
    report.request_evidence = recentResponseRequests.sort((a, b) => a.request_no - b.request_no)
  }
  report.browser_off_origin_blocked = externalBlocked
  const reportPath = join(evidence, 'report.json')
  const writeReport = value => writeFile(reportPath, `${JSON.stringify(value, null, 2)}\n`, { mode: 0o600 })
  if (kv) {
    report.fixture_model = kvModel?.counts()
    const kvSteps = report.steps.kv ??= {}
    for (const step of ['setup', '01-relay', '02-skeleton', '03-conflict', '04-review', '05-restart-and-discard', '06-retry', '07-p4', '08-mobile', 'final-cli']) {
      kvSteps[step] ??= { status: step === '06-retry' && process.env.OOB_KV_AUTO_RETRY !== '1' ? 'disabled' : 'not_run' }
    }
    // The failure summary never includes provider responses or captured requests.
    try {
      assert(safeEvidenceText(JSON.stringify(report), evidenceForbidden))
      await writeReport(report)
      report.evidence_scan = { files: await verifyKVEvidence(evidence, evidenceForbidden), passed: true }
      await writeReport(report)
    } catch {
      await rm(evidence, { recursive: true, force: true })
      console.log(JSON.stringify({ ok: false, error: 'evidence_scan_failed' }))
      process.exitCode = 1
    }
  } else await writeReport(report)
  if (process.exitCode !== 1 || report.evidence_scan?.passed || !kv) console.log(JSON.stringify({ ...report, evidence }))
  if (!report.ok) process.exitCode = 1
}
