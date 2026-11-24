import assert from 'node:assert/strict'
import { spawn, type ChildProcess } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { once } from 'node:events'
import { mkdtemp, readFile, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { createInterface } from 'node:readline'
import { fileURLToPath } from 'node:url'
import { chromium } from 'playwright-core'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '../../../..')
const bin = process.env.SOUS_CORE_BIN || join(root, 'build', 'core', process.platform === 'win32' ? 'sous.exe' : 'sous')
const web = process.env.SOUS_WEB_BUILD || join(root, 'build', 'web')
const home = await mkdtemp(join(tmpdir(), 'sous-model-e2e-'))
const profile = join(home, 'supervisor.yaml')
const reserved = Bun.serve({ hostname: '127.0.0.1', port: 0, fetch: () => new Response() })
const port = reserved.port
reserved.stop(true)
const origin = `http://localhost:${port}`
const key = `test-only-${randomUUID()}`
const rejectedKey = `test-only-${randomUUID()}`
const offlineMessage = '模型配置前保存的离线消息'
const liveMessage = '失败的模型探测后继续使用原配置'
// The lead's connection test asks for one call of this tool (acpagent.ProbeModel).
const probeTool = 'sous_connection_check'
let hub: ChildProcess | undefined

type ModelView = { configured: boolean; mode?: 'local' | 'remote'; kind?: string; model?: string; base_url?: string; effort?: string; key_set: boolean; notice?: string }
type Binding = { selection: string; module: string; state: string; generation: number }
type Message = { role: string; content: string; error?: boolean }
type ProviderRequest = { model: string; stream: boolean; messages: Message[]; tools?: { function: { name: string } }[] }
const requests: { path: string; method: string; keyMatches: boolean; body: ProviderRequest }[] = []
const listings: { path: string; keyMatches: boolean }[] = []
const userTexts = () => [offlineMessage, liveMessage, '重启后的负责人仍可连接原模型']
const isProbe = (body: ProviderRequest) => body.tools?.some(t => t.function.name === probeTool) ?? false
const provider = Bun.serve({ hostname: '127.0.0.1', port: 0, async fetch(request) {
  const path = new URL(request.url).pathname
  const rejected = path.startsWith('/rejected/')
  const keyMatches = request.headers.get('Authorization') === `Bearer ${rejected ? rejectedKey : key}`
  // The upstream may itself reflect a credential in an error. The Hub must not.
  const reflect = () => new Response(`Rejected fixture credential: ${request.headers.get('Authorization')}`, { status: 503 })
  if (request.method === 'GET' && path.endsWith('/models')) {
    listings.push({ path, keyMatches })
    if (rejected) return reflect()
    if (path !== '/v1/models' || !keyMatches) return new Response(null, { status: 401 })
    return Response.json({ object: 'list', data: [{ id: 'desktop-sse-fixture', object: 'model' }] })
  }
  const body = await request.json() as ProviderRequest
  requests.push({ path, method: request.method, keyMatches, body })
  if (rejected) return reflect()
  if (path !== '/v1/chat/completions' || body.model !== 'desktop-sse-fixture' || !keyMatches) {
    return new Response(null, { status: 400 })
  }
  const sse = (delta: unknown) => `data: ${JSON.stringify({ choices: [{ index: 0, delta }] })}\n\n`
  const headers = { 'Content-Type': 'text/event-stream' }
  if (isProbe(body)) {
    return new Response(sse({ tool_calls: [{ index: 0, id: 'probe', type: 'function', function: { name: probeTool, arguments: '{"ok":true}' } }] }) + 'data: [DONE]\n\n', { headers })
  }
  // The lead reads every unanswered message in one turn, and the board
  // (prompts.Tail) rides in the same user message: reply to the newest one.
  const last = body.messages.findLast(m => m.role === 'user')?.content ?? ''
  const text = String(last)
  const answered = userTexts().filter(t => text.includes(t)).at(-1) ?? text
  return new Response(sse({ content: `本机夹具回复：${answered}` }) + 'data: [DONE]\n\n', { headers })
} })
const modelURL = `http://127.0.0.1:${provider.port}/v1`
const rejectedURL = `http://127.0.0.1:${provider.port}/rejected`

function assertNoKey(text: string, source: string) {
  assert(!text.includes(key) && !text.includes(rejectedKey), `${source} echoed a fixture API key`)
}

async function start() {
  // This is the managed Desktop assembly with browser Passkey (Windows style),
  // not the native Desktop authentication pipe or standalone CLI model YAML.
  const child = spawn(bin, ['hub', '--app-managed', '--desktop-agent-switch', '--agent', 'acp', '--home', home, '--web-dir', web, '--listen', `127.0.0.1:${port}`], {
    stdio: ['pipe', 'pipe', 'pipe'],
  })
  hub = child
  let logs = ''
  child.stderr!.on('data', b => { logs = (logs + b).slice(-8192) })
  const ready = await new Promise<{ origin: string; setup_url: string }>((accept, reject) => {
    const reader = createInterface({ input: child.stdout!, crlfDelay: Infinity })
    const timer = setTimeout(() => reject(new Error(`Hub readiness timed out: ${logs}`)), 10000)
    child.once('error', error => { clearTimeout(timer); reject(error) })
    child.once('exit', code => { clearTimeout(timer); reject(new Error(`Hub exited: ${code} ${logs}`)) })
    reader.once('line', line => { clearTimeout(timer); try { accept(JSON.parse(line)) } catch (e) { reject(e) } })
  })
  assert.equal(ready.origin, origin)
  return ready
}

async function stop() {
  const child = hub
  hub = undefined
  if (!child?.pid || child.exitCode !== null || child.signalCode !== null) return
  const exited = once(child, 'exit')
  const kill = setTimeout(() => child.kill('SIGKILL'), 8000)
  try { child.stdin!.end(); await exited } finally { clearTimeout(kill) }
}

function assertProbe(path: string, model: string) {
  const matching = requests.filter(r => r.path === path && isProbe(r.body))
  assert(matching.length >= 1, `expected a connection test at ${path}`)
  for (const probe of matching) {
    assert.equal(probe.method, 'POST')
    assert.equal(probe.keyMatches, true, 'connection test must authenticate with the candidate key')
    assert.equal(probe.body.model, model)
    assert.equal(probe.body.stream, true)
    const sent = probe.body.messages.filter(m => m.role !== 'system')
    assert.equal(sent.length, 1, 'probe must not expose saved workspace messages')
    assert(!userTexts().some(t => JSON.stringify(sent).includes(t)), 'probe must not expose saved workspace messages')
    assert.deepEqual(probe.body.tools?.map(t => t.function.name), [probeTool], 'probe must not be granted workspace tools')
  }
  if (!path.startsWith('/rejected/')) assert.equal(matching.length, 1, `expected exactly one connection test at ${path}`)
}

try {
  const { setup_url } = await start()
  assert(setup_url, 'fresh workspace must issue a Passkey setup link')
  const browser = await chromium.launch({ executablePath: process.env.SOUS_TEST_CHROMIUM, headless: true })
  try {
    const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, serviceWorkers: 'block' })
    const outsideBrowserRequests: string[] = []
    await context.route('**/*', route => {
      const requestOrigin = new URL(route.request().url()).origin
      if (requestOrigin === origin) return route.continue()
      outsideBrowserRequests.push(requestOrigin)
      return route.abort()
    })
    const page = await context.newPage()
    const cdp = await context.newCDPSession(page)
    await cdp.send('WebAuthn.enable')
    await cdp.send('WebAuthn.addVirtualAuthenticator', { options: {
      protocol: 'ctap2', transport: 'internal', hasResidentKey: true, hasUserVerification: true,
      isUserVerified: true, automaticPresenceSimulation: true,
    } })
    await page.goto(setup_url)
    await page.getByRole('button', { name: '为本机工作区创建 Passkey' }).click()

    const composer = page.getByRole('textbox', { name: '消息', exact: true })
    const welcome = page.getByRole('main', { name: '欢迎', exact: true })
    const unconfigured = page.getByText(/还没选模型。消息会保存/)
    // Settings → 模型 and the first-run welcome share one model form.
    const form = page.getByRole('form', { name: '选择模型' })
    const kindField = form.getByRole('combobox', { name: '接口类型', exact: true })
    const urlField = form.getByLabel('地址', { exact: true })
    const keyField = form.getByLabel('密钥（可选）', { exact: true })
    const modelField = form.getByLabel('模型', { exact: true })
    const settings = page.getByRole('dialog', { name: '设置' })
    const openSettings = async () => {
      await page.getByRole('button', { name: '设置', exact: true }).first().click()
      await settings.getByRole('button', { name: '模型', exact: true }).click()
    }
    const closeSettings = () => page.getByRole('button', { name: '关闭设置', exact: true }).last().click()
    async function get<T>(path: string): Promise<T> {
      const reply = await page.evaluate(async path => {
        const response = await fetch(`/api/v1${path}`, { cache: 'no-store' })
        return { status: response.status, body: await response.text() }
      }, path)
      assertNoKey(reply.body, `GET ${path}`)
      assert.equal(reply.status, 200, `GET ${path}`)
      return JSON.parse(reply.body) as T
    }
    const getModel = () => get<ModelView>('/supervisor/model')
    const getBinding = async () => (await get<{ supervisor: Binding }>('/capabilities')).supervisor
    async function send(content: string) {
      await composer.fill(content)
      const waiting = page.waitForResponse(r => r.url().endsWith('/messages') && r.request().method() === 'POST')
      await composer.press('Enter')
      assert.equal((await waiting).status(), 202)
      await page.getByText(content, { exact: true }).first().waitFor()
    }
    async function fillCustom(url: string, apiKey: string) {
      await page.getByRole('group', { name: '模型服务' }).getByRole('button', { name: /^自定义/ }).click()
      await form.waitFor()
      await kindField.selectOption('openai-chat')
      await urlField.fill(url)
      await keyField.fill(apiKey)
    }
    async function saveModel(button: string) {
      const waiting = page.waitForResponse(r => new URL(r.url()).pathname === '/api/v1/supervisor/model' && r.request().method() === 'PUT')
      await form.getByRole('button', { name: button, exact: true }).click()
      const response = await waiting
      assert.equal(Object.hasOwn(response.request().postDataJSON(), 'mode'), false)
      const body = await response.text()
      assertNoKey(body, 'PUT /supervisor/model')
      return { status: response.status(), body: JSON.parse(body) }
    }

    // First run: the welcome page asks for a model; nothing is contacted.
    await welcome.waitFor()
    await welcome.getByRole('group', { name: '模型服务' }).waitFor()
    const initial = await getModel()
    assert.equal(initial.configured, false)
    assert.equal(initial.key_set, false)
    assert.equal(initial.model, undefined)
    assert.equal(initial.base_url, undefined)
    assert.equal(Object.hasOwn(initial, 'api_key'), false)
    const binding = await getBinding()
    assert.equal(binding.selection, 'lead', 'Desktop defaults to the resident lead')
    assert.equal(binding.module, '', 'the lead is not started without a model')
    assert.equal(binding.state, 'unconfigured')
    await welcome.getByRole('button', { name: '稍后再选，先看看', exact: true }).click()
    await composer.waitFor()
    await unconfigured.waitFor()
    await send(offlineMessage)
    const { threads } = await get<{ threads: { kind: string; id: string }[] }>('/threads')
    const main = threads.find(t => t.kind === 'main')
    assert(main, 'workspace must have a main thread')
    const messages = async () => (await get<{ messages: Message[] }>(`/threads/${main.id}/messages`)).messages
    async function waitForReply(text: string) {
      const reply = `本机夹具回复：${text}`
      await page.getByText(reply, { exact: true }).first().waitFor()
      await page.waitForFunction(async ({ id, reply }) => {
        const response = await fetch(`/api/v1/threads/${id}/messages`, { cache: 'no-store' })
        if (!response.ok) return false
        const { messages } = await response.json() as { messages: Message[] }
        return messages.some(m => m.role === 'assistant' && !m.error && m.content === reply)
      }, { id: main!.id, reply })
    }
    async function assertOffline() {
      await assert.rejects(readFile(profile), { code: 'ENOENT' }, 'unconfigured Desktop must not write a default profile')
      const history = await messages()
      assert.equal(history.some(m => m.role === 'user' && m.content === offlineMessage), true)
      assert.equal(history.some(m => m.role === 'assistant'), false)
      assert.equal(requests.length + listings.length, 0, 'unconfigured Desktop must not contact a model')
      assert.equal(await page.getByText('正在思考', { exact: true }).count(), 0)
    }
    await assertOffline()
    await stop()
    assert(!(await start()).setup_url, 'restarted workspace must not issue another setup link')
    await page.reload()
    await unconfigured.waitFor()
    await page.getByText(offlineMessage, { exact: true }).first().waitFor()
    assert.deepEqual(await getBinding(), binding)
    await assertOffline()
    console.log('Fresh managed Desktop defaults to the lead without a model and keeps offline messages across a restart')

    // A new browser session shows the welcome again until a model is chosen.
    await page.evaluate(() => sessionStorage.clear())
    await page.reload()
    await welcome.waitFor()
    await fillCustom(modelURL, key)
    await modelField.waitFor()
    await page.waitForFunction(() => [...document.querySelectorAll('form[aria-label="选择模型"] select')].some(s => (s as HTMLSelectElement).value === 'desktop-sse-fixture'))
    assert(listings.some(l => l.path === '/v1/models' && l.keyMatches), 'the model list must be read with the candidate key')
    const saved = await saveModel('开始')
    assert.equal(saved.status, 200, JSON.stringify(saved.body))
    const savedModel = await getModel()
    assert.equal(savedModel.configured, true)
    assert.equal(savedModel.kind, 'openai-chat')
    assert.equal(savedModel.model, 'desktop-sse-fixture')
    assert.equal(savedModel.base_url, modelURL)
    assert.equal(savedModel.key_set, true)
    assert.deepEqual(saved.body.model, savedModel)
    assert.equal(saved.body.supervisor.selection, 'lead')
    assert.equal(saved.body.supervisor.module, 'lead')
    assert.equal(saved.body.supervisor.generation, binding.generation + 1)
    assertProbe('/v1/chat/completions', 'desktop-sse-fixture')
    const savedProfile = await readFile(profile, 'utf8')
    assertNoKey(savedProfile, 'saved supervisor.yaml')
    assert.doesNotMatch(savedProfile, /^mode:/m, 'new model settings must not persist an address mode')
    await composer.waitFor()
    assertNoKey(await page.locator('body').innerText(), 'workspace UI after saving the model')
    await waitForReply(offlineMessage)

    await openSettings()
    await form.waitFor()
    assert.equal(await keyField.inputValue(), '', 'a saved key must not be populated back into the form')
    await fillCustom(rejectedURL, rejectedKey)
    await modelField.fill('rejected-fixture')
    const rejected = await saveModel('保存')
    assert.equal(rejected.status, 502, JSON.stringify(rejected.body))
    assert(rejected.body.error.code, 'a failed test must keep its error category')
    const alert = form.getByRole('alert')
    await alert.waitFor()
    assertNoKey(await alert.innerText(), 'probe failure UI')
    assertProbe('/rejected/chat/completions', 'rejected-fixture')
    assert.deepEqual(await getModel(), savedModel, 'failed probe must not write the candidate profile')
    assert.deepEqual(await getBinding(), saved.body.supervisor, 'failed probe must not change the running binding')
    assert.equal(await readFile(profile, 'utf8'), savedProfile, 'failed probe must not rewrite the model YAML')
    assertNoKey(await settings.innerText(), 'model settings UI')
    await closeSettings()
    await send(liveMessage)
    await waitForReply(liveMessage)
    assert(requests.some(r => r.path === '/v1/chat/completions' && r.keyMatches && JSON.stringify(r.body.messages).includes(liveMessage)), 'original provider and key must still serve turns')

    await stop()
    const requestsBeforeRestart = requests.length
    assert(!(await start()).setup_url)
    await page.reload()
    await composer.waitFor()
    assert.deepEqual(await getModel(), savedModel, 'the last known-good profile must survive restart')
    assert.deepEqual(await getBinding(), saved.body.supervisor, 'the saved lead binding must resume after restart')
    assert.equal(requests.length, requestsBeforeRestart, 'restart must not probe or replay completed messages')
    const history = await messages()
    for (const text of [offlineMessage, liveMessage]) {
      assert(history.some(m => m.role === 'user' && m.content === text), 'restart lost the saved user message')
      assert(history.some(m => m.role === 'assistant' && !m.error && m.content === `本机夹具回复：${text}`), 'restart lost the saved lead reply')
    }
    await openSettings()
    await form.waitFor()
    await settings.getByText('desktop-sse-fixture').first().waitFor()
    assert.equal(await kindField.inputValue(), 'openai-chat')
    assert.equal(await urlField.inputValue(), modelURL)
    assert.equal(await keyField.inputValue(), '', 'saved key must remain write-only across restart')
    assertNoKey(await settings.innerText(), 'model settings UI')
    await closeSettings()
    const afterRestart = '重启后的负责人仍可连接原模型'
    await send(afterRestart)
    await waitForReply(afterRestart)
    const resumedRequests = requests.slice(requestsBeforeRestart).filter(r => !isProbe(r.body))
    assert.equal(resumedRequests.length, 1, 'only the new turn may contact the provider after restart')
    assert.equal(resumedRequests[0].path, '/v1/chat/completions')
    assert.equal(resumedRequests[0].keyMatches, true, 'the persisted key must authenticate after restart')
    assert(String(resumedRequests[0].body.messages.findLast(m => m.role === 'user')?.content).includes(afterRestart))
    assert.deepEqual(outsideBrowserRequests, [], 'browser must never contact a provider directly')
    console.log('Welcome model picker listed models, tested and saved the lead model; failed probe kept the prior profile and key, and restart preserved both profile and chat history without echoing the key')
  } finally { await browser.close() }
} finally {
  await stop()
  provider.stop(true)
  await rm(home, { recursive: true, force: true })
}
