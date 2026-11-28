import assert from 'node:assert/strict'
import { spawn, type ChildProcess } from 'node:child_process'
import { createHash, randomUUID } from 'node:crypto'
import { once } from 'node:events'
import { access, chmod, copyFile, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { networkInterfaces } from 'node:os'
import { join, resolve } from 'node:path'
import { createInterface } from 'node:readline'
import { chromium } from 'playwright-core'

assert.equal(process.platform, 'darwin')
assert.equal(process.arch, 'arm64')
const bundle = process.env.SOUS_AUTO_APP ?? resolve('../../../../build/desktop/sous.app')
const binary = join(bundle, 'Contents/MacOS/sous')
const web = join(bundle, 'Contents/Resources/web')
const temp = await mkdtemp('/private/tmp/sa-e2e-')
const home = join(temp, 'desktop-debug')
const project = join(temp, 'project')
const key = `fixture-${randomUUID()}`
const live = process.env.SOUS_AUTO_LIVE_PROFILE_HOME
const sentinel = join(temp, 'host-only.txt')
let hub: ChildProcess | undefined
let logs = ''
let broker: ReturnType<typeof Bun.serve> | undefined
let browser: Awaited<ReturnType<typeof chromium.launch>> | undefined
let debugPage: { screenshot(o: { path: string }): Promise<unknown> } | undefined
const reserve = Bun.serve({ hostname: '127.0.0.1', port: 0, fetch: () => new Response() })
const port = reserve.port
reserve.stop(true)
const origin = `http://localhost:${port}`
const runtime = `/private/tmp/sous-auto-${process.getuid?.()}-${createHash('sha256').update(home).digest('hex').slice(0, 10)}`
let began = 0, final = 0, supervisorCalls = 0, unexpectedEgress = 0
const evidence: string[] = []
const prompt = live ? '请派一个助手实际执行这个任务，任务标题写「修复真实 Guest 验收用例」：只修 note.txt，让它的内容等于 fixed；不要修改 test.sh。验收命令用 sh test.sh。' : '请实际修复失败的测试（首个夹具）。'
const title = '修复真实 Guest 验收用例'
const retryPrompt = '请实际修改样例并验证（返工夹具）'
const failedPrompt = '请实际修改样例并验证（失败夹具）'
const unboundPrompt = '请实际修改样例并验证（无授权夹具）'
let retries = 0
const titles: Record<string, string> = { [prompt]: title, [retryPrompt]: '返工验收', [failedPrompt]: '失败验收', [unboundPrompt]: '无授权验收' }
const verify = 'sh test.sh'
// Helper tasks run Codex CLI in the Debian helper image as the unprivileged
// helper user (uid 1000). Public network is allowed; the host and the LAN are not.
const gateway = `gw=$(awk '$2=="00000000"{print $3; exit}' /proc/net/route); [ -n "$gw" ] && printf '%d.%d.%d.%d' 0x\${gw:6:2} 0x\${gw:4:2} 0x\${gw:2:2} 0x\${gw:0:2}`
const addresses = Object.values(networkInterfaces()).flat().filter(x => x?.family === 'IPv4' && !x.internal).map(x => x!.address).filter(x => /^\d+\.\d+\.\d+\.\d+$/.test(x)).slice(0, 3)
const canary = Bun.serve({ hostname: '0.0.0.0', port: 0, fetch() { unexpectedEgress++; return new Response('unexpected egress') } })
const isolatedCommand = `set -eu; test "$(id -u)" = 1000; grep -q ' /workspace .* - ext4 ' /proc/self/mountinfo; test ! -e '${sentinel}'; test ! -e .env; test ! -e /Users; if env | grep -E 'SOUS_MANAGED|MSB_PATH|API_KEY'; then exit 41; fi; for addr in $(${gateway} || true) ${addresses.join(' ')}; do if curl -m 2 -s -o /dev/null http://$addr:${canary.port}/fixture; then exit 42; fi; done; printf 'isolated-fixture-ok\n'; printf fixed > note.txt; sh test.sh`


function sse(delta: unknown) {
  return new Response(`data: ${JSON.stringify({ choices: [{ index: 0, delta }] })}\n\ndata: [DONE]\n\n`, { headers: { 'Content-Type': 'text/event-stream' } })
}
const call = (id: string, name: string, args: unknown, index = 0) => ({ index, id, type: 'function', function: { name, arguments: JSON.stringify(args) } })
function timeout<T>(p: Promise<T>, ms: number, label: string) {
  let timer: ReturnType<typeof setTimeout>
  return Promise.race([p, new Promise<never>((_, reject) => { timer = setTimeout(() => reject(Error(`${label} timed out: ${logs}`)), ms) })]).finally(() => clearTimeout(timer))
}
async function stop() {
  const p = hub
  hub = undefined
  if (!p?.pid || p.exitCode !== null || p.signalCode !== null) return
  const done = once(p, 'exit')
  const kill = setTimeout(() => p.kill('SIGKILL'), 26000)
  try { p.stdin!.end(); await done } finally { clearTimeout(kill) }
}
let rpcID = 0
async function start() {
  const p = spawn(binary, ['hub', '--app-managed', '--desktop-agent-switch', '--desktop-native-auth', '--desktop-debug-workspace', '--desktop-auto-work', '--agent', 'acp', '--home', home, '--web-dir', web, '--listen', `127.0.0.1:${port}`], { stdio: ['pipe', 'pipe', 'pipe'] })
  hub = p
  p.stderr!.on('data', x => { logs = (logs + x).slice(-16000) })
  const iterator = createInterface({ input: p.stdout!, crlfDelay: Infinity })[Symbol.asyncIterator]()
  const line = async () => {
    const it = await timeout(iterator.next(), 15000, 'desktop pipe')
    assert(!it.done, logs)
    return JSON.parse(it.value)
  }
  const ready = await line()
  assert.equal(ready.auto_work, 1)
  assert.equal(ready.origin, origin)
  return async (action: string, extra = {}) => {
    const id = ++rpcID
    p.stdin!.write(JSON.stringify({ id, action, ...extra }) + '\n')
    const r = await line()
    assert.equal(r.id, id)
    assert(!r.error, `${action}: ${r.error}`)
    return r.data
  }
}

try {
  await mkdir(home, { mode: 0o700 }); await mkdir(project, { mode: 0o700 })
  await writeFile(join(project, 'test.sh'), 'set -eu\ntest "$(cat note.txt)" = fixed\n')
  await writeFile(join(project, 'note.txt'), 'broken')
  await writeFile(join(project, '.env'), 'synthetic-secret-not-for-model')
  await writeFile(join(project, '.gitignore'), '.env\n')
  await writeFile(sentinel, 'host canary')
  for (const args of [['init', '-q', '-b', 'main'], ['add', '-A'], ['-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-q', '-m', 'fixture']]) {
    assert.equal(Bun.spawnSync(['git', ...args], { cwd: project }).exitCode, 0, `git ${args[0]}`)
  }
  const hubTools = ['task_execute', 'project_list', 'memory_search', 'reply', 'ask']
  // The lead decides from the user messages of this turn (with the board
  // in the same message); helpers are Codex conversations relayed by the host.
  if (!live) broker = Bun.serve({ hostname: '127.0.0.1', port: 0, idleTimeout: 120, async fetch(r) {
    assert.equal(r.headers.get('Authorization'), `Bearer ${key}`)
    if (r.method === 'GET') return Response.json({ object: 'list', data: [{ id: 'auto-work-fixture', object: 'model' }] })
    type Msg = { role: string; content?: unknown; tool_call_id?: string }
    type Tool = { function: { name: string; parameters?: { properties?: Record<string, { type?: string }> } } }
    const body = await r.json() as { messages: Msg[]; tools?: Tool[] }
    const text = (m?: Msg) => typeof m?.content === 'string' ? m.content : JSON.stringify(m?.content ?? '')
    const available = (body.tools ?? []).map(t => t.function.name)
    const lastUser = body.messages.findLastIndex(m => m.role === 'user')
    const replies = body.messages.slice(lastUser + 1).filter(m => m.role === 'tool')
    let first = lastUser
    while (first > 0 && body.messages[first - 1].role === 'user') first--
    // Only what the user wrote: not task news (which quotes task titles) and not the board.
    const asked = body.messages.slice(first, lastUser + 1).map(text).filter(t => !t.includes('这是 Sous 的自动通知')).map(t => t.split('【本轮环境】')[0]).join('\n')
    if (available.includes('sous_connection_check')) return sse({ tool_calls: [call('probe', 'sous_connection_check', { ok: true })] })
    if (available.includes('stay_silent')) {
      // The lead. A turn on task news alone has no task_execute.
      const fixture = [prompt, retryPrompt, failedPrompt, unboundPrompt].find(p => asked.includes(p))
      if (!fixture) return sse({ content: '收到。' })
      assert(available.includes('task_execute'), `a turn with user input must offer task_execute: ${JSON.stringify(body.messages.slice(-4).map(m => [m.role, text(m).slice(-600)]))}`)
      supervisorCalls++
      if (replies.length) {
        // The same task both times; its state may have moved on in between.
        const taskOf = (m?: Msg) => /已登记任务 ([0-9A-Z]{26})/.exec(text(m))?.[1] ?? text(m)
        assert.equal(taskOf(replies[0]), taskOf(replies[1]), 'repeat from same turn must be idempotent')
        return sse({ content: /没有允许助手访问|未授权/.test(text(replies[0])) ? '当前项目未授权，未启动执行。' : '本机任务已提交，结果会自动回报。' })
      }
      const job = { title: titles[fixture], goal: fixture, acceptance: 'sh test.sh 退出码为 0', verify }
      return sse({ tool_calls: [call('run1', 'task_execute', job), call('run2', 'task_execute', job, 1)] })
    }
    assert(!available.some(t => hubTools.includes(t)), `Guest never receives Hub tools: ${available}`)
    assert(!JSON.stringify(body).includes('synthetic-secret-not-for-model'))
    const goal = body.messages.filter(m => m.role === 'user').map(text).join('\n')
    const again = goal.includes('host-observed verification command exited nonzero')
    const shouldFail = goal.includes('失败夹具') || (goal.includes('返工夹具') && !again)
    if (!replies.length) {
      began++
      if (again) retries++
      const command = shouldFail ? 'printf wrong > note.txt; sh test.sh' : isolatedCommand
      const shell = body.tools?.find(t => ['shell', 'exec_command', 'local_shell', 'shell_command'].includes(t.function.name))
      assert(shell, `Codex offered no shell tool: ${available}`)
      const props = shell.function.parameters?.properties ?? {}
      const args = props.cmd ? { cmd: command } : props.command?.type === 'string' ? { command } : { command: ['bash', '-lc', command] }
      return sse({ tool_calls: [call('exec1', shell.function.name, args)] })
    }
    const output = text(replies.at(-1))
    evidence.push(output)
    if (!shouldFail) assert(output.includes('isolated-fixture-ok'), output)
    final++
    return sse({ content: '已在隔离工作区修复 note.txt 并运行测试。' })
  } })
  let rpc = await start()
  if (live) {
    await stop()
    const yaml = await readFile(join(live, 'supervisor.yaml'), 'utf8')
    const ref = /^api_key_ref:\s*([a-f0-9]{32})\s*$/m.exec(yaml)?.[1]
    await copyFile(join(live, 'supervisor.yaml'), join(home, 'supervisor.yaml'))
    await chmod(join(home, 'supervisor.yaml'), 0o600)
    if (ref) {
      await mkdir(join(home, 'supervisor-keys'), { mode: 0o700 })
      const dest = join(home, 'supervisor-keys', ref)
      await copyFile(join(live, 'supervisor-keys', ref), dest)
      await chmod(dest, 0o600)
    }
    const sql = (args: string[]) => {
      const p = Bun.spawnSync(['/usr/bin/sqlite3', ...args], { stdout: 'pipe', stderr: 'pipe' })
      assert.equal(p.exitCode, 0, 'Cannot seed isolated profile binding')
      return p.stdout.toString().trim()
    }
    const raw = sql(['-readonly', join(live, 'workspace/hub.db'), "SELECT value FROM settings WHERE key='workspace.supervisor_binding'"])
    const persisted = JSON.parse(raw) as { selection: string; identity: string; generation: number }
    assert(['acp', 'lead'].includes(persisted.selection)); assert.match(persisted.identity, /^[a-f0-9]{64}$/); assert(Number.isSafeInteger(persisted.generation))
    const binding = JSON.stringify({ selection: 'acp', identity: persisted.identity, generation: persisted.generation })
    sql([join(home, 'workspace/hub.db'), `INSERT INTO settings(key,value) VALUES('workspace.supervisor_binding','${binding}')`])
    rpc = await start()
  }
  browser = await chromium.launch({ executablePath: process.env.SOUS_TEST_CHROMIUM, headless: true, chromiumSandbox: true })
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, serviceWorkers: 'block' })
  await context.route('**/*', route => new URL(route.request().url()).origin === origin ? route.continue() : route.abort())
  const page = await context.newPage()
  debugPage = page
  async function login() {
    await page.goto(origin)
    const grant = await rpc('desktop-login', { outcome: 'debug' })
    const code = await page.evaluate(async grant => (await fetch('/api/v1/auth/desktop', { method: 'POST', body: JSON.stringify({ grant }), headers: { 'Content-Type': 'application/json' } })).status, grant)
    assert.equal(code, 200)
    await page.reload()
    // A fresh workspace opens on the model picker until a model is chosen.
    await page.getByRole('main', { name: '工作台' }).or(page.getByRole('main', { name: '欢迎' })).waitFor()
  }
  async function api(path: string, method = 'GET', data?: unknown, status?: number) {
    const response = await page.evaluate(async ({ path, method, data }) => {
      const csrf = document.cookie.split(/;\s*/).find(c => c.startsWith('sous_csrf='))?.slice('sous_csrf='.length) ?? ''
      const res = await fetch('/api/v1' + path, { method, body: data === undefined ? undefined : JSON.stringify(data), headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf } })
      return { ok: res.ok, status: res.status, raw: await res.text() }
    }, { path, method, data })
    const raw = response.raw
    assert(!raw.includes(key) && !raw.includes(project), 'API leaked a credential or absolute project path')
    if (status !== undefined) assert.equal(response.status, status, raw)
    else assert(response.ok, raw)
    return JSON.parse(raw)
  }
  await login()
  const binding = (await api('/capabilities')).supervisor
  if (live) assert.equal(binding.module, 'lead', 'copied configuration did not load')
  else assert.equal((await api('/supervisor/model', 'PUT', { generation: binding.generation, kind: 'openai-chat', model: 'auto-work-fixture', base_url: `http://127.0.0.1:${broker!.port}/v1`, api_key: key })).supervisor.module, 'lead')
  const { id: pid } = await api('/projects', 'POST', { name: '隔离执行验收项目' }, 201)
  assert.equal((await api(`/projects/${pid}/auto-work`)).enabled, false)
  assert.equal(await rpc('auto-project', { project: pid }), '隔离执行验收项目')
  await rpc('auto-bind', { project: pid, directory: project })
  assert.deepEqual(await api(`/projects/${pid}/auto-work`), { ready: true, enabled: true })
  await page.goto(`${origin}/#/project=${pid}`)
  await page.reload() // a hash change alone keeps the welcome page loaded before the model was saved
  await page.getByRole('button', { name: '打开项目对话', exact: true }).click()
  const input = page.getByRole('region', { name: '和 sous 聊 隔离执行验收项目' }).getByRole('textbox', { name: '消息', exact: true })
  await input.fill(prompt)
  const posted = page.waitForResponse(r => r.url().endsWith('/messages') && r.request().method() === 'POST')
  await input.press('Enter')
  assert.equal((await posted).status(), 202)
  // No further UI click, pipe call, or work-action API is issued until done.
  let id = ''
  for (let i=0; i<(live ? 1200 : 180) && !id; i++) {
    const { tasks } = await api(`/tasks?project_id=${pid}`)
    id = tasks?.find((t: { title: string; status: string }) => (live || t.title === title) && ['done', 'failed', 'blocked'].includes(t.status))?.id ?? ''
    if (!id) await Bun.sleep(250)
  }
  if (!id) {
    const { threads } = await api(`/threads?project_id=${pid}`)
    const diagnostics = await Promise.all(threads.map((t: { id: string }) => api(`/threads/${t.id}/messages`)))
    throw new Error(`Task not settled: ${JSON.stringify({ diagnostics, supervisorCalls, began, final, logs })}`)
  }
  const { task } = await api(`/tasks/${id}`)
  const { work } = await api(`/tasks/${id}/auto-work`)
  assert.equal(task.status, 'done', JSON.stringify({ work, task, evidence, logs }))
  assert.equal(task.agent_pref, 'sous-codex')
  assert.equal(work.baseline_exit, 1)
  assert.equal(work.verify_exit, 0)
  assert.deepEqual(work.changes, [{ path: 'note.txt', operation: 'modified' }])
  const file = await api(`/tasks/${id}/auto-work/files/0`)
  assert.equal(file.before.text, 'broken')
  assert.equal(file.after.text.trim(), 'fixed')
  // Delivery is a branch sous/<slug>: the working tree and HEAD stay as they were.
  const helperTask = await api(`/auto-tasks/${id}`)
  assert.equal(helperTask.state, 'done')
  assert.match(helperTask.branch, /^sous\/[a-z0-9-]+$/)
  const git = (...args: string[]) => {
    const p = Bun.spawnSync(['git', ...args], { cwd: project, stdout: 'pipe', stderr: 'pipe' })
    assert.equal(p.exitCode, 0, `git ${args.join(' ')}: ${p.stderr}`)
    return p.stdout.toString().trim()
  }
  assert.equal(git('show', `refs/heads/${helperTask.branch}:note.txt`), 'fixed')
  assert.equal(git('symbolic-ref', '--short', 'HEAD'), 'main')
  assert.equal(git('status', '--porcelain', '--untracked-files=no'), '')
  assert.equal(await readFile(join(project, 'note.txt'), 'utf8'), 'broken')
  assert.equal(await readFile(sentinel, 'utf8'), 'host canary')
  assert.equal((await api(`/tasks?project_id=${pid}`)).tasks.length, 1)
  if (!live) { assert.equal(began, 1); assert.equal(final, 1); assert.equal(supervisorCalls, 2) }; assert.equal(unexpectedEgress, 0)
  await assert.rejects(access(join(runtime, '.sous-active-run')), { code: 'ENOENT' })
  const thread = helperTask.thread_id
  const messages = (await api(`/threads/${thread}/messages`)).messages
  assert(messages.some((m: { kind: string; content: string }) => m.kind === 'report' && m.content.includes(`改动在分支 ${helperTask.branch}`)))
  await page.goto(`${origin}/#/task=${id}`)
  await page.getByRole('heading', { name: '安全环境 · 已完成' }).waitFor()
  assert.equal(await page.getByText('还没有执行过', { exact: true }).count(), 0)
  await page.getByText('日志', { exact: true }).click()
  await page.getByText('Verification exit 0', { exact: false }).waitFor()
  await page.getByText('查看改动', { exact: true }).click()
  await page.getByRole('button', { name: '修改 note.txt' }).click()
  await page.getByText('fixed', { exact: true }).waitFor()
  await stop(); rpc = await start(); await login()
  assert.equal((await api(`/tasks/${id}/auto-work`)).work.state, 'done')
  assert.equal((await api(`/tasks/${id}/auto-work/files/0`)).after.text.trim(), 'fixed')
  assert.equal((await api(`/auto-tasks/${id}`)).branch, helperTask.branch)
  if (live) { console.log('PASS: configured live model, real Guest, Codex helper, 1→0 verification, branch delivery and restart.'); process.exitCode = 0 } else {
  assert.equal(began, 1, 'restart must not rerun completed work')
  const settle = async (title: string) => {
    for (let i=0; i<180; i++) {
      const t = (await api(`/tasks?project_id=${pid}`)).tasks?.find((x: { title: string; status: string }) => x.title === title && ['done','failed','blocked'].includes(x.status))
      if (t) return (await api(`/tasks/${t.id}/auto-work`)).work
      await Bun.sleep(250)
    }
    throw Error(`did not settle: ${title}`)
  }
  await api(`/threads/${thread}/messages`, 'POST', { content: retryPrompt }, 202)
  const retried = await settle(titles[retryPrompt])
  assert.equal(retried.state, 'done'); assert.equal(retried.baseline_exit, 1); assert.equal(retries, 1)
  await api(`/threads/${thread}/messages`, 'POST', { content: failedPrompt }, 202)
  const failed = await settle(titles[failedPrompt])
  assert.equal(failed.state, 'failed'); assert.equal(failed.verify_exit, 1); assert.equal(retries, 2)
  await assert.rejects(access(join(runtime, '.sous-active-run')), { code: 'ENOENT' })
  assert.equal(await readFile(join(project, 'note.txt'), 'utf8'), 'broken')
  // This --agent acp fixture exercises legacy work, not the P3 approval writer.
  assert.equal((await api(`/auto-tasks/${id}`)).merge, undefined)
  // Merging is the explicit step that changes the current branch.
  assert.equal((await api(`/auto-tasks/${id}/merge`, 'POST', {})).task.state, 'merged')
  assert.equal(await readFile(join(project, 'note.txt'), 'utf8'), 'fixed')
  assert.equal(git('symbolic-ref', '--short', 'HEAD'), 'main')
  await rpc('auto-revoke', { project: pid })
  assert.equal((await api(`/projects/${pid}/auto-work`)).enabled, false)
  const beginAfterRevoke = began
  await api(`/threads/${thread}/messages`, 'POST', { content: unboundPrompt }, 202)
  for (let i=0; i<80; i++) {
    if ((await api(`/threads/${thread}/messages`)).messages.some((m: { content: string }) => m.content === '当前项目未授权，未启动执行。')) break
    if (i === 79) throw Error('no supervisor rejection observed')
    await Bun.sleep(250)
  }
  assert.equal(began, beginAfterRevoke)
  assert.equal((await api(`/tasks?project_id=${pid}`)).tasks.length, 3)
  console.log('PASS: real Chrome → Hub → lead → task_execute (deduplicated) → private project grant → real microVM/owned ext4 → Codex in the helper image via the host model relay → baseline 1/final 0 → branch delivery without touching the working tree → task card result → restart; bounded retry, terminal failure, explicit merge and revoked grant were verified.')
  }
} finally {
  if (logs && process.env.SOUS_TEST_VERBOSE) console.log(logs)
  if (process.env.SOUS_TEST_SCREENSHOT) await debugPage?.screenshot({ path: process.env.SOUS_TEST_SCREENSHOT }).catch(() => {})
  await browser?.close()
  await stop()
  broker?.stop(true)
  canary.stop(true)
  await rm(temp, { recursive: true, force: true })
  // Do not remove a runtime whose Guest might still need reconciliation.
  if (await access(join(runtime, '.sous-active-run')).then(() => false).catch(e => e.code === 'ENOENT')) await rm(runtime, { recursive: true, force: true })
}
