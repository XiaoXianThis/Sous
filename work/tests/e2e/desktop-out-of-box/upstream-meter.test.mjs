import assert from 'node:assert/strict'
import { createServer, request } from 'node:http'
import test from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { upstreamEvidence } from './upstream-evidence.mjs'
import { forwardUpstream } from './upstream-meter.mjs'

// Offline loopback only: a local stand-in upstream behind a local meter.
const listen = async server => {
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
  return `http://127.0.0.1:${server.address().port}`
}
const close = server => new Promise(resolve => {
  if (!server.listening) return resolve()
  server.close(() => resolve())
  server.closeAllConnections()
})
const accounted = summary => [...Object.values(summary.status), ...Object.values(summary.without_status)]
  .reduce((sum, n) => sum + n, 0)
const noTransport = { request_error: 0, request_timeout: 0, response_error: 0 }

async function harness(upstreamHandler, options = {}) {
  const summary = upstreamEvidence(), stopped = []
  const upstream = createServer(upstreamHandler)
  const target = new URL('/responses', await listen(upstream))
  const meter = createServer((req, res) => forwardUpstream({ req, res, summary, target, request,
    headers: { 'content-type': 'application/json' }, signal: options.signal, stopOn5xx: options.stopOn5xx,
    onStop: status => stopped.push(status), timeoutMs: options.timeoutMs }))
  const url = new URL('/responses', await listen(meter))
  return { summary, stopped, meter, url, async done() { await close(meter); await close(upstream) } }
}

function post(url) {
  const client = request(url, { method: 'POST', headers: { 'content-type': 'application/json' } })
  client.on('error', () => {})
  client.end('{}')
  return client
}
const answered = client => new Promise(resolve => client.once('response', resolve))

async function settled(summary) {
  for (let i = 0; i < 400 && accounted(summary) < 1; i++) await delay(5)
  assert.equal(accounted(summary), 1, JSON.stringify(summary))
}

function holding() {
  const held = []
  let arrived
  const reached = new Promise(resolve => { arrived = resolve })
  return { held, reached, handler: (req, res) => { held.push(res); req.resume(); arrived() } }
}

test('meter closed while a request waits for headers records the cancellation (live-V4jVhl)', async () => {
  const upstream = holding()
  const h = await harness(upstream.handler)
  try {
    post(h.url)
    await upstream.reached
    await close(h.meter) // The order the driver's finally uses before it checks accounting.
    await settled(h.summary)
    assert.deepEqual(h.summary.status, {})
    assert.deepEqual(h.summary.without_status, { downstream_cancelled: 1 })
    assert.deepEqual(h.summary.transport, noTransport)
  } finally {
    upstream.held.forEach(res => res.destroy())
    await h.done()
  }
})

test('a 200 stream cut by the Hub keeps its status and is marked interrupted', async () => {
  const h = await harness((req, res) => { req.resume(); res.writeHead(200, { 'content-type': 'text/event-stream' }); res.write('data: a\n\n') })
  const client = post(h.url)
  const response = await answered(client)
  await new Promise(resolve => response.once('data', resolve))
  client.destroy()
  await settled(h.summary)
  for (let i = 0; i < 400 && !Object.keys(h.summary.interrupted_after_status).length; i++) await delay(5)
  assert.deepEqual(h.summary.status, { 200: 1 })
  assert.deepEqual(h.summary.interrupted_after_status, { downstream_cancelled: 1 })
  await h.done()
})

test('a complete 200 stream is a plain success', async () => {
  const h = await harness((req, res) => { req.resume(); res.writeHead(200, { 'content-type': 'text/event-stream' }); res.end('data: done\n\n') })
  const response = await answered(post(h.url))
  response.resume()
  await new Promise(resolve => response.once('end', resolve))
  await delay(20)
  assert.deepEqual(h.summary.status, { 200: 1 })
  assert.deepEqual(h.summary.without_status, {})
  assert.deepEqual(h.summary.interrupted_after_status, {})
  assert.deepEqual(h.summary.transport, noTransport)
  await h.done()
})

test('upstream reset before headers is a request error', async () => {
  const h = await harness(req => req.socket.destroy())
  const response = await answered(post(h.url))
  assert.equal(response.statusCode, 502)
  await settled(h.summary)
  assert.deepEqual(h.summary.without_status, { request_error: 1 })
  assert.equal(h.summary.transport.request_error, 1)
  await h.done()
})

test('upstream silence past the timeout is a request timeout', async () => {
  const upstream = holding()
  const h = await harness(upstream.handler, { timeoutMs: 50 })
  const response = await answered(post(h.url))
  assert.equal(response.statusCode, 502)
  await settled(h.summary)
  assert.deepEqual(h.summary.without_status, { request_timeout: 1 })
  assert.deepEqual(h.summary.transport, { ...noTransport, request_timeout: 1 })
  upstream.held.forEach(res => res.destroy())
  await h.done()
})

test('strict stop before headers is recorded as upstream_stopped', async () => {
  const upstream = holding(), stop = new AbortController()
  const h = await harness(upstream.handler, { signal: stop.signal })
  const client = post(h.url)
  await upstream.reached
  stop.abort(new Error('model_http_5xx'))
  await answered(client)
  await settled(h.summary)
  assert.deepEqual(h.summary.without_status, { upstream_stopped: 1 })
  assert.deepEqual(h.summary.transport, noTransport)
  upstream.held.forEach(res => res.destroy())
  await h.done()
})

test('a 5xx in strict mode keeps its status and asks to stop', async () => {
  const h = await harness((req, res) => { req.resume(); res.writeHead(503).end() }, { stopOn5xx: true })
  const response = await answered(post(h.url))
  assert.equal(response.statusCode, 503)
  await settled(h.summary)
  assert.deepEqual(h.summary.status, { 503: 1 })
  assert.deepEqual(h.stopped, [503])
  assert.deepEqual(h.summary.interrupted_after_status, {})
  await h.done()
})
