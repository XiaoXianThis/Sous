import assert from 'node:assert/strict'
import { createServer } from 'node:http'
import { randomUUID } from 'node:crypto'
import { guestCommand, jobs, longReviewReason, marker, question, shortReviewReason } from './kv-fixture.mjs'


const model = 'gpt-5.4'
const answer = '17 × 19 = 323。'
const content = (type, extra) => ({ type, ...extra })
const message = (type, text) => ({ id: `msg_${randomUUID()}`, type: 'message', role: 'assistant', status: 'completed',
  content: [content(type, { text, annotations: [] })] })
const call = (id, name, args) => ({ id: `fc_${id}`, type: 'function_call', status: 'completed', call_id: id, name, arguments: JSON.stringify(args) })

// Only this listener can answer offline. No proxy, upstream base URL, or model credentials
// are read here. Both bot models and the bundled ACP Guest hit this same Responses wire.
export async function startKVModel(readers) {
  let active, requestCount = 0, failures = 0, summaryChecked = false
  let retryFailures = 0, retryRequests = 0
  const mismatch = Object.create(null)
  const release = new Map()
  const dispatched = new Set()
  const ordinary = new Map()
  let guestRequests = 0, watchedQueueItem, queueWitnesses = 0
  const counts = () => ({ scripted_requests: requestCount, upstream_requests: 0, unexpected_requests: failures, mismatches: { ...mismatch } })
  const summaryReceived = () => summaryChecked
  const hold = key => {
    if (!release.has(key)) {
      let resume
      const pending = new Promise(resolve => { resume = resolve })
      release.set(key, { paused: true, pending, resume })
    }
  }
  const resume = key => {
    const gate = release.get(key)
    if (gate) { gate.paused = false; gate.resume() }
  }
  const phase = (key, data = {}) => { active = { ...data, key }; retryFailures = retryRequests = 0 }
  const isFinished = (input, key) => input.some(i => i.type === 'function_call_output' && i.call_id?.startsWith(`kv_${key}_`))
  const issue = (key, tools, name, args) => {
    assert(tools.has(name), 'missing_tool')
    return call(`kv_${key}_${randomUUID().replaceAll('-', '')}`, name, args)
  }
  const goTool = (key, tools, args) => issue(key, tools, 'exec_command', args)
  const handle = async (body, signal) => {
    const tools = new Set(body.tools?.filter(t => t.type === 'function').map(t => t.name) ?? [])
    const sousNS = body.tools?.find(t => t.type === 'namespace' && t.name === 'mcp__sous')
    const flatSousAsk = tools.has('mcp__sous__ask')
    const namespacedSousAsk = (sousNS?.tools ?? []).some(t => t.type === 'function' && t.name === 'ask')
    for (const member of sousNS?.tools ?? []) {
      if (member.type === 'function') tools.add(`${sousNS.name}__${member.name}`)
    }
    const input = Array.isArray(body.input) ? body.input : []
    const text = JSON.stringify(input)
    const emit = (key, name, args) => issue(key, tools, name, args)
    const chat = text => [message('output_text', text)]
    const wait = key => {
      const gate = release.get(key)
      if (!gate?.paused) return Promise.resolve()
      gate.entered = true
      return new Promise((resolve, reject) => {
        if (signal.aborted) return reject(signal.reason)
        const abort = () => reject(signal.reason)
        signal.addEventListener('abort', abort, { once: true })
        gate.pending.then(() => { signal.removeEventListener('abort', abort); resolve() })
      })
    }
    if (tools.has('sous_connection_check')) return [emit('probe', 'sous_connection_check', { ok: true })]
    if (readers.scenarioOutput) {
      const scenarioOutput = await readers.scenarioOutput(body)
      if (scenarioOutput !== undefined) return scenarioOutput
    }
    if (/independent code reviewer/.test(body.instructions ?? '')) {
      const defect = text.includes('+ // TODO_UNSAFE_LONG') ? longReviewReason
        : text.includes('+ // TODO_UNSAFE') ? shortReviewReason : undefined
      if (defect) await wait('rejected-review')
      if (text.includes('+ // KV values are persisted as JSON.')) await wait('corrected-review')
      return chat(JSON.stringify({ merge: !defect, confidence: 'high', reason: defect ?? '本次改动满足验收。' }))
    }
    if (tools.has('exec_command')) {
      const latest = input.findLast(i => i.role === 'user')
      const recent = JSON.stringify(latest ?? {})
      const candidates = [...Object.keys(jobs), 'repair']
      const kind = recent.includes('任务：解决交付冲突') ? 'repair' : candidates.find(k => recent.includes(marker(k)))
      assert(kind, 'unrecognized_guest_task')
      if (isFinished(input, `guest-${kind}`)) {
        if (kind !== 'question') assert(text.includes(`kv-fixture-${kind}-written`), 'missing_guest_witness')
        return chat('## 结果\n已完成本次 KV 任务；交给宿主验收。')
      }
      if (kind === 'question') {
        guestRequests++
        await wait('guest-question')
        assert(flatSousAsk || namespacedSousAsk, sousNS ? 'guest_namespace_no_ask' : 'guest_missing_sous_mcp')
        const invocation = emit('guest-question', 'mcp__sous__ask', {
          request_id: 'kv-child-question', question, wait: true, deadline: Date.now() + 19 * 60_000, on_expire: 'close',
        })
        // Reply in a form actually advertised; an unrelated member of the
        // Sous namespace does not turn a top-level declaration into a nested one.
        if (namespacedSousAsk) Object.assign(invocation, { name: 'ask', namespace: sousNS.name })
        return [invocation]
      }
      await wait(`guest-${kind}`)
      return [goTool(`guest-${kind}`, tools, { cmd: guestCommand(kind), yield_time_ms: 1000, max_output_tokens: 1000 })]
    }
    const silent = () => tools.has('stay_silent') ? [emit('silent', 'stay_silent', {})] : []
    if (!active || (!tools.has('delegate') && !tools.has('stay_silent'))) return silent()
    const { key } = active
    const tail = JSON.stringify(input.at(-1) ?? {})
    if (watchedQueueItem && tail.includes('collaboration_queue') && tail.includes(watchedQueueItem)) {
      queueWitnesses++
      return silent()
    }
    const normal = [...ordinary].find(([id, tag]) => text.includes(tag) && readers.ordinaryActive?.(id))
    if (normal && !tail.includes('collaboration_queue')) {
      await wait('ordinary')
      return chat('普通用户请求仍完成。')
    }
    if (key === 'summary-check' && tools.has('handoff') && text.includes(marker(key))) {
      const context = `${body.instructions ?? ''}\n${text}`
      assert(!active.messages.some(m => context.includes(m.body)), 'supervisor_private_body')
      assert(active.messages.every(m => context.includes(m.summary)), 'missing_supervisor_summary')
      summaryChecked = true
      return silent()
    }
    if (key === 'retry' && text.includes(marker(active.case ?? key))) {
      retryRequests++
      if (active.effect && !isFinished(input, 'retry-effect')) {
        return [emit('retry-effect', 'send', { to: 'user', kind: 'info', body: active.effect })]
      }
      if (retryFailures === 2) await wait('retry-third')
      if (retryFailures++ < (active.failures ?? 0)) {
        const code = active.rejection
        return { rejection: code === 'auth' ? 401 : code === 'quota' ? 429 : 503,
          cause: code === 'auth' ? 'invalid_api_key' : code === 'quota' ? 'insufficient_quota' : 'server_error' }
      }
      return chat('重试后已处理同一条 KV 消息。')
    }
    if (key === 'relay') {
      if (tools.has('handoff')) {
        if (!isFinished(input, 'relay-sup') && text.includes(marker('relay'))) {
          const id = await readers.userMessage(active)
          assert(id, 'missing_fixture_message')
          return [emit('relay-sup', 'handoff', { message_id: id, to: `bot:${active.recipient.bot_id}` })]
        }
      } else if (text.includes(marker('relay')) && tools.has('reply') && !isFinished(input, 'relay-lead')) {
        const copy = await readers.handoff(active)
        if (copy) {
          await wait('relay-answer')
          return [emit('relay-lead', 'reply', { ref: copy.id, body: answer })]
        }
      }
      return silent()
    }
    if (active.jobs && text.includes(marker(key)) && !isFinished(input, key)) {
      const id = await readers.userMessage(active)
      assert(id, 'missing_fixture_message')
      if (dispatched.has(id)) return silent()
      dispatched.add(id)
      return active.jobs.map(kind => {
        const [title, brief, paths] = jobs[kind]
        const data = { helper: 'codex', kind: 'dev', authorization_id: id, title,
          brief: `${marker(kind)} ${brief} ${active.combined ?? ''}`.trim(), acceptance: brief,
          scope: { objects: [{ type: 'project', id: active.lead.project_id }], operations: ['execute'], paths },
          deadline: Date.now() + 3_600_000 }
        if (kind !== 'question') data.verify = 'go test ./...'
        return emit(key, 'delegate', data)
      })
    }
    if (active.topic && tools.has('collaboration_open')) {
      const c = readers.collaboration(active.topic)
      const members = [active.lead.bot_id, active.peer.bot_id]
      const send = (from, opts) => emit(`${key}-send`, 'collaboration_send', {
        collaboration_id: c.id, to: `bot:${members.find(id => id !== from)}`, priority: 'normal', ...opts,
      })
      const turn = !tools.has('handoff') && text.includes('collaboration_queue') && c && readers.activeCollaboration(c.id)
      if (turn) {
        const messages = readers.collaborationMessages(c.id)
        const turnKey = `${key}-turn-${turn.id.replace(/[^A-Za-z0-9-]/g, '')}`
        if (isFinished(input, turnKey)) return silent()
        if (active.mode === 'exchange') {
          const incoming = messages.find(m => m.intent === 'ask' && m.recipient === turn.bot_id && readers.questionOpen(m.id))
          return incoming ? [emit(turnKey, 'collaboration_answer', { ref: incoming.id, body: '数量为四，已确认。' })] : silent()
        }
        if (active.mode === 'stop') {
          await wait(`${key}-active`)
          return silent()
        }
        return [emit(turnKey, 'collaboration_send', { collaboration_id: c.id, to: `bot:${members.find(id => id !== turn.bot_id)}`,
          priority: 'normal', intent: 'tell', body: `KV progress witness ${c.rounds}`, summary: `协作进展 ${c.rounds}`,
          ...(active.mode === 'quota-fill' ? { ttl_seconds: 7200 } : {}) })]
      }
      const back = text.includes(marker(`${key}-back`))
      if (!text.includes(marker(key)) && !back) return silent()
      if (!c) return [emit(`${key}-open`, 'collaboration_open', { peer: `bot:${active.peer.bot_id}`, topic: active.topic })]
      const out = readers.collaborationMessages(c.id)
      if (active.mode === 'open-only') return silent()
      if (!out.some(m => m.sender === active.lead.bot_id)) {
        return active.mode === 'exchange'
          ? [send(active.lead.bot_id, { intent: 'tell', body: 'KV-P4 私有全文：JSON 文件名暂定 kv.json。', summary: '已确定存储格式。' }),
            send(active.lead.bot_id, { intent: 'ask', body: 'KV-P4 私有全文：命令数核对（第一方向）。', summary: '请核对命令数。' })]
          : [send(active.lead.bot_id, { intent: 'tell', body: `KV starts ${key}`, summary: '开始协作。', ttl_seconds: active.mode === 'quota-fill' ? 7200 : 1800 })]
      }
      if (active.mode === 'exchange' && back && !out.some(m => m.sender === active.peer.bot_id && m.body.startsWith('KV-P4 私有全文：'))) {
        return [send(active.peer.bot_id, { intent: 'tell', body: 'KV-P4 私有全文：另一方向接受 JSON。', summary: '已确认存储格式。' }),
          send(active.peer.bot_id, { intent: 'ask', body: 'KV-P4 私有全文：命令数核对（反方向）。', summary: '请确认命令数。' })]
      }
      return silent()
    }
    return silent()
  }
  const server = createServer(async (req, res) => {
    const io = new AbortController()
    res.once('close', () => io.abort())
    try {
      if (req.url === '/v1/models' && req.method === 'GET') { requestCount++; return res.end(JSON.stringify({ object: 'list', data: [{ id: model, object: 'model' }] })) }
      if (req.url !== '/v1/responses' || req.method !== 'POST') { failures++; return res.writeHead(404).end() }
      let bytes = 0
      const chunks = []
      for await (const chunk of req) {
        bytes += chunk.length
        assert(bytes <= 2 * 1024 * 1024, 'Oversized fixture request')
        chunks.push(chunk)
      }
      const body = JSON.parse(Buffer.concat(chunks))
      requestCount++
      assert(body.model === model, 'unexpected_model')
      const out = await handle(body, io.signal)
      if (out.rejection) return res.writeHead(out.rejection, { 'content-type': 'application/json', 'retry-after': '1' })
        .end(JSON.stringify({ error: { code: out.cause, message: 'Scripted model failure' } }))
      const id = `resp_${randomUUID()}`
      const response = { id, object: 'response', status: 'completed', output: out, usage: { input_tokens: 10, output_tokens: 2, total_tokens: 12 } }
      if (!body.stream) return res.writeHead(200, { 'content-type': 'application/json' }).end(JSON.stringify(response))
      res.writeHead(200, { 'content-type': 'text/event-stream' })
      const event = value => res.write(`event: ${value.type}\ndata: ${JSON.stringify(value)}\n\n`)
      event({ type: 'response.created', response: { id, status: 'in_progress' } })
      for (const [output_index, item] of out.entries()) {
        event({ type: 'response.output_item.added', output_index, item: { ...item, status: 'in_progress' } })
        if (item.type === 'message') event({ type: 'response.output_text.delta', output_index, content_index: 0, item_id: item.id, delta: item.content[0].text })
        event({ type: 'response.output_item.done', output_index, item })
      }
      event({ type: 'response.completed', response })
      res.end()
    } catch (error) {
      if (!io.signal.aborted) {
        failures++
        const code = ['missing_tool', 'unrecognized_guest_task', 'missing_guest_witness', 'missing_fixture_message', 'unexpected_model',
          'supervisor_private_body', 'missing_supervisor_summary', 'guest_namespace_no_ask', 'guest_missing_sous_mcp']
          .includes(error.message) ? error.message : 'invalid_scripted_request'
        mismatch[code] = (mismatch[code] ?? 0) + 1
        res.writeHead(500, { 'content-type': 'application/json' }).end('{"error":{"message":"fixture contract mismatch"}}')
      }
    }
  })
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(0, '127.0.0.1', resolve) })
  return { server, config: { model, url: `http://127.0.0.1:${server.address().port}/v1` }, phase, hold, resume, counts,
    guestRequests: () => guestRequests,
    trackOrdinary: (conversation, tag) => ordinary.set(conversation, tag),
    trackQueueItem: id => { watchedQueueItem = id; queueWitnesses = 0 },
    queueWitnesses: () => queueWitnesses,
    retryRequests: () => retryRequests, waiting: key => Boolean(release.get(key)?.entered && release.get(key)?.paused), summaryReceived }
}
