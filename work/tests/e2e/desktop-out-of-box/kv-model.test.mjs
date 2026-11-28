import assert from 'node:assert/strict'
import { test } from 'node:test'
import { execFileSync } from 'node:child_process'
import { mkdtemp, readFile, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { baseUsage, combinedUsage, guestCommand, longReviewReason, marker, shortReviewReason, sources } from './kv-fixture.mjs'
import { startKVModel } from './kv-model.mjs'
import { safeEvidenceText } from './kv-project.mjs'

async function wire(t, readers) {
  const model = await startKVModel(readers)
  t.after(() => { model.server.closeAllConnections(); model.server.close() })
  const response = async (tools, input = [], extra = {}) => {
    const r = await fetch(`${model.config.url}/responses`, { method: 'POST', redirect: 'error',
      body: JSON.stringify({ model: model.config.model, tools: tools.map(name => ({ type: 'function', name })), input, stream: false, ...extra }),
    })
    return { status: r.status, body: await r.json() }
  }
  return { model, response }
}
const line = (key) => [{ role: 'user', content: marker(key) }]
const result = item => ({ type: 'function_call_output', call_id: item.call_id, output: 'ok' })

test('relay uses the exact IDs and waits for explicit UI release', async t => {
  const { model, response } = await wire(t, { userMessage: () => 'user-message', handoff: () => ({ id: 'copy' }) })
  model.phase('relay', { lead: { id: 'supervisor' }, recipient: { bot_id: 'lead' } })
  const probe = (await response(['sous_connection_check'])).body.output[0]
  assert.deepEqual(JSON.parse(probe.arguments), { ok: true })
  const handoff = (await response(['stay_silent', 'handoff'], line('relay'))).body.output[0]
  assert.deepEqual(JSON.parse(handoff.arguments), { message_id: 'user-message', to: 'bot:lead' })
  const next = (await response(['stay_silent', 'handoff'], [...line('relay'), result(handoff)])).body.output[0]
  assert.equal(next.name, 'stay_silent')
  model.hold('relay-answer')
  let returned = false
  const reply = response(['stay_silent', 'reply'], line('relay')).then(r => { returned = true; return r })
  // The harmless check forces a real round trip through the same local server.
  await response(['sous_connection_check'])
  assert.equal(returned, false)
  model.resume('relay-answer')
  const output = (await reply).body.output[0]
  assert.equal(output.name, 'reply')
  assert.deepEqual(JSON.parse(output.arguments), { ref: 'copy', body: '17 × 19 = 323。' })
  assert.equal(model.counts().upstream_requests, 0)
})

test('paired dispatch sends two scoped calls and does not repeat after tool results', async t => {
  const { model, response } = await wire(t, { userMessage: () => 'instruction' })
  model.phase('parallel', { lead: { project_id: 'project' }, jobs: ['separators', 'case'] })
  const out = (await response(['stay_silent', 'delegate'], line('parallel'))).body.output
  assert.equal(out.length, 2)
  assert.notEqual(out[0].call_id, out[1].call_id)
  for (const item of out) {
    const args = JSON.parse(item.arguments)
    assert.equal(args.authorization_id, 'instruction')
    assert.deepEqual(args.scope, { objects: [{ type: 'project', id: 'project' }], operations: ['execute'], paths: ['main.go'] })
    assert.equal(args.verify, 'go test ./...')
  }
  const sent = (await response(['stay_silent', 'delegate'], [...line('parallel'), ...out.map(result)])).body.output
  assert.deepEqual(sent.map(x => x.name), ['stay_silent'])
})

test('independent review distinguishes one-sentence and multi-sentence rejection fixtures', async t => {
  const { response } = await wire(t, {})
  for (const [diff, reason] of [['+ // TODO_UNSAFE', shortReviewReason], ['+ // TODO_UNSAFE_LONG', longReviewReason]]) {
    const { status, body } = await response([], [{ role: 'user', content: diff }], { instructions: 'independent code reviewer' })
    assert.equal(status, 200)
    assert.deepEqual(JSON.parse(body.output[0].content[0].text), { merge: false, confidence: 'high', reason })
  }
  assert(guestCommand('rejected-long').includes('// TODO_UNSAFE_LONG'))
})

test('fixture only injects opted-in transient failures, then succeeds', async t => {
  const { model, response } = await wire(t, {})
  model.phase('retry', { failures: 2 })
  assert.equal((await response(['stay_silent'], line('retry'))).status, 503)
  assert.equal((await response(['stay_silent'], line('retry'))).status, 503)
  assert.equal((await response(['stay_silent'], line('retry'))).status, 200)
  assert.equal(model.retryRequests(), 3)
  assert.equal(model.counts().unexpected_requests, 0)
})

test('auth and provider-quota failures carry only their structured fixture codes', async t => {
  const { model, response } = await wire(t, {})
  for (const [rejection, status, code] of [['auth', 401, 'invalid_api_key'], ['quota', 429, 'insufficient_quota']]) {
    model.phase('retry', { failures: Infinity, rejection })
    const result = await response(['stay_silent'], line('retry'))
    assert.equal(result.status, status)
    assert.equal(result.body.error.code, code)
  }
  assert.equal(model.counts().upstream_requests, 0)
})

test('a Guest ask is a namespaced function with a resumable request ID', async t => {
  const { response } = await wire(t, {})
  const out = (await response([], line('question'), { tools: [
    { type: 'function', name: 'exec_command' },
    { type: 'namespace', name: 'mcp__sous', tools: [{ type: 'function', name: 'ask' }] },
  ] })).body.output[0]
  assert.equal(out.name, 'ask')
  assert.equal(out.namespace, 'mcp__sous')
  const args = JSON.parse(out.arguments)
  assert.equal(args.request_id, 'kv-child-question')
  assert.equal(args.wait, true)
  assert(args.deadline > Date.now())
})

test('a flat Sous ask stays flat even if a different Sous tool is namespaced', async t => {
  const { model, response } = await wire(t, {})
  const r = await response([], line('question'), { tools: [
    { type: 'function', name: 'exec_command' },
    { type: 'function', name: 'mcp__sous__ask' },
    { type: 'namespace', name: 'mcp__sous', tools: [{ type: 'function', name: 'inbox' }] },
  ] })
  assert.equal(r.status, 200)
  const [out] = r.body.output
  assert.equal(out.name, 'mcp__sous__ask')
  assert.equal(out.namespace, undefined)
  assert.equal(JSON.parse(out.arguments).request_id, 'kv-child-question')
  assert.equal(model.counts().unexpected_requests, 0)
})

test('a Guest question rejects missing, bare, foreign, and non-function ask declarations', async t => {
  const { model, response } = await wire(t, {})
  const cases = [
    [],
    [{ type: 'function', name: 'ask' }],
    [{ type: 'function', name: 'mcp__other__ask' }],
    [{ type: 'namespace', name: 'mcp__other', tools: [{ type: 'function', name: 'ask' }] }],
    [{ type: 'namespace', name: 'mcp__sous', tools: [{ type: 'custom', name: 'ask' }] }],
  ]
  for (const tools of cases) {
    const r = await response([], line('question'), { tools: [{ type: 'function', name: 'exec_command' }, ...tools] })
    assert.equal(r.status, 500)
    assert.equal(r.body.output, undefined)
  }
  assert.deepEqual(model.counts().mismatches, { guest_missing_sous_mcp: 4, guest_namespace_no_ask: 1 })
  assert.equal(model.counts().upstream_requests, 0)
})

test('scope witnesses distinguish an ordinary turn from one resumed queue item', async t => {
  const { model, response } = await wire(t, { ordinaryActive: id => id === 'lead', collaboration: () => undefined })
  model.phase('stop-target', { topic: 'separate collaboration' })
  model.trackOrdinary('lead', marker('ordinary'))
  const replied = (await response(['stay_silent'], line('ordinary'))).body.output[0]
  assert.equal(replied.content[0].text, '普通用户请求仍完成。')
  model.trackQueueItem('original-pending-id')
  const queue = id => ({ role: 'user', content: `<data from="collaboration_queue">引用 ${id}</data>` })
  await response(['stay_silent'], [queue('other-id')])
  await response(['stay_silent'], [queue('original-pending-id'), ...line('ordinary')])
  assert.equal(model.queueWitnesses(), 0, 'History and unrelated queue items are not evidence')
  const claimed = (await response(['stay_silent'], [queue('original-pending-id')])).body.output[0]
  assert.equal(claimed.name, 'stay_silent')
  assert.equal(model.queueWitnesses(), 1)
})

test('exact fixture command output works from a fresh directory', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'sous-kv-fixture-'))
  t.after(() => rm(dir, { recursive: true, force: true }))
  const execute = kind => execFileSync('sh', ['-c', guestCommand(kind)], { cwd: dir, encoding: 'utf8' })
  const main = () => readFile(join(dir, 'main.go'), 'utf8')
  assert.match(execute('skeleton'), /kv-fixture-skeleton-written/u)
  for (const [file, bytes] of Object.entries(sources)) {
    assert.deepEqual(await readFile(join(dir, file)), Buffer.from(bytes), `Fixture is not canonical: ${file}`)
  }
  assert((await main()).includes(baseUsage))
  execute('separators')
  execute('repair')
  assert((await main()).includes(combinedUsage))
  execute('rejected')
  assert((await main()).includes('// TODO_UNSAFE'))
  execute('corrected')
  assert(!(await main()).includes('// TODO_UNSAFE'))
  assert((await main()).includes('// KV values are persisted as JSON.'))
  const go = (...args) => execFileSync('go', args, { cwd: dir, encoding: 'utf8',
    env: { ...process.env, GOENV: 'off', GOTOOLCHAIN: 'local', GOPROXY: 'off', GOSUMDB: 'off', KV_FILE: join(dir, 'fixture.json') } })
  go('test', '-count=1', './...')
  assert.equal(go('run', '.'), `${combinedUsage}\n`)
  assert.equal(go('run', '.', 'set', 'key', '值'), '')
  assert.equal(go('run', '.', 'get', 'key'), '值\n')
  assert.equal(go('run', '.', 'list'), 'key=值\n')
  assert.deepEqual(JSON.parse(await readFile(join(dir, 'fixture.json'), 'utf8')), { key: '值' })
  assert.equal(go('run', '.', 'delete', 'key'), '')
  assert.equal(go('run', '.', 'list'), '')
})

test('evidence denies credential patterns, actual addresses and known values', () => {
  assert(safeEvidenceText('{"report":"passed"}', ['non-secret-fixture-value']))
  for (const v of ['Bearer ABCDEFGHIJKLMNOP', 'sk-ABCDEFGHIJKLMNOP', 'http://127.0.0.1:1000', 'https://example.invalid', 'TEST.EXAMPLE.INVALID', 'test-token-value']) {
    assert.equal(safeEvidenceText(v, ['test.example.invalid', 'test-token-value']), false)
  }
})
